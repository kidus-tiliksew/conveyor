import { expect, type Page, type Route, test } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import {
  issuedTokenValue,
  mockSettingsPage,
  openSettingsRow,
  settingsRowHeader,
  settingsStages,
} from './helpers/settings'

const workspaceConfig = {
  workspace: 'demo',
  max_bounces: 2,
  work_order_queue_timeout: '24h',
  execution_settings: {
    control_plane: { triage: { model: 'gpt', timeout: '20m' } },
    spec: { model: 'gpt', model_policy: 'explicit', harness: 'codex', timeout: '30m' },
    implementation: { model: 'gpt', model_policy: 'explicit', harness: 'codex', timeout: '2h' },
    review: { execution: 'mcp', timeout: '1h', fallback_model: 'gpt', fallback_harness: 'codex' },
  },
  routing: { stages: {} },
  harnesses: [],
  review: { seats: [] },
  setups: [],
  default_setup: '',
  execution: {
    default_plan_state: 'needed',
    merge_approval: true,
    implement_concurrency: 1,
    review_concurrency: 1,
    first_activity_timeout: '2m',
  },
  repos: [],
}

const notFound = {
  status: 404,
  json: {
    error: 'workspace_not_found',
    message: 'Conveyor cannot open this workspace.',
    unchanged: 'This request changed nothing.',
    next_step: { actor: 'operator', text: 'Choose a workspace from your workspace list.' },
  },
}

type MembershipState = {
  members: Array<{
    user_id: string
    email: string
    display_name: string
    role: 'viewer' | 'executor' | 'contributor' | 'maintainer' | 'operator'
  }>
  invitations: Array<{
    email: string
    role: 'viewer' | 'executor' | 'contributor' | 'maintainer' | 'operator'
    invited_by_display_name: string
  }>
  soleOperator: boolean
  resendDeliveries: Record<string, 'sent' | 'fallback'>
  // Emails with an account that holds no binding in this workspace.
  accounts: Array<{ user_id: string; email: string; display_name: string }>
  // Invitations still listed by the page but already revoked or accepted on
  // the server.
  staleInvitations: string[]
}

function membershipDefaults(): MembershipState {
  return {
    members: [
      { user_id: 'usr_owner', email: 'owner@example.test', display_name: 'Ada Owner', role: 'operator' },
      { user_id: 'usr_member', email: 'member@example.test', display_name: 'Bo Member', role: 'contributor' },
    ],
    invitations: [],
    soleOperator: false,
    resendDeliveries: {},
    accounts: [],
    staleInvitations: [],
  }
}

/**
 * Mount the workspace page as either an operator or an ordinary member. The
 * member case reproduces the server contract exactly: the operator-only reads
 * answer 404, which is how the surface learns it must stay read-only.
 */
async function mockWorkspace(page: Page, role: 'operator' | 'member' | 'viewer', state: MembershipState) {
  await page.addInitScript((_sessionOnly) => {
    localStorage.setItem('conveyor-theme', 'dark')
    localStorage.setItem('conveyor-workspace', 'demo')
  }, role === 'viewer')
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const operatorOnly = role === 'operator'

    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me') {
      const workspaceRole = role === 'operator' ? 'operator' : role === 'viewer' ? 'viewer' : 'contributor'
      return route.fulfill({
        json: callerIdentity(
          {
            id: `usr_${role}`,
            email: `${role}@example.test`,
            display_name: role,
            role: workspaceRole,
          },
          route.request(),
        ),
      })
    }
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    if (path === '/v1/pending-proposals') return route.fulfill({ json: { items: [], attention: { total: 0 } } })
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 2, database: 'postgres', repos: [] } })
    if (path === '/v1/workspace/config') return route.fulfill({ json: { document: workspaceConfig, version: 1 } })

    if (path === '/v1/workspaces/demo/members' && request.method() === 'GET') {
      return route.fulfill({
        json: state.members.map((member) => ({ ...member, workspace_id: 'demo', created_at: '2026-08-01T00:00:00Z' })),
      })
    }
    if (path === '/v1/workspaces/demo/members' && request.method() === 'POST') {
      const body = request.postDataJSON() as {
        email: string
        role: 'viewer' | 'executor' | 'contributor' | 'maintainer' | 'operator'
      }
      const email = body.email.trim().toLowerCase()
      const member = state.members.find((candidate) => candidate.email.toLowerCase() === email)
      if (member) {
        if (state.soleOperator && member.role === 'operator' && body.role !== 'operator') {
          return route.fulfill({
            status: 409,
            json: {
              error: 'last_workspace_operator',
              message: 'cannot demote the sole workspace operator; grant another operator first',
            },
          })
        }
        member.role = body.role
        // A grant to an existing account issues no sign-in link.
        return route.fulfill({ status: 201, json: { email, role: body.role } })
      }
      const account = state.accounts.find((candidate) => candidate.email.toLowerCase() === email)
      if (account) {
        state.accounts = state.accounts.filter((candidate) => candidate !== account)
        state.members.push({ ...account, role: body.role })
        return route.fulfill({ status: 201, json: { email, role: body.role } })
      }
      state.invitations.push({ email, role: body.role, invited_by_display_name: 'Ada Owner' })
      return route.fulfill({ status: 201, json: { email, role: body.role, delivery: 'sent' } })
    }
    if (path.startsWith('/v1/workspaces/demo/members/') && request.method() === 'DELETE') {
      if (state.soleOperator) {
        return route.fulfill({
          status: 409,
          json: {
            error: 'last_workspace_operator',
            message: 'cannot revoke the sole workspace operator; grant another operator first',
          },
        })
      }
      const userID = decodeURIComponent(path.split('/').pop() ?? '')
      state.members = state.members.filter((member) => member.user_id !== userID)
      return route.fulfill({ status: 204, body: '' })
    }
    if (path === '/v1/workspaces/demo/invitations' && request.method() === 'GET') {
      if (!operatorOnly) return route.fulfill(notFound)
      return route.fulfill({
        json: state.invitations.map((invitation) => ({
          ...invitation,
          workspace_id: 'demo',
          invited_by: 'usr_owner',
          created_at: '2026-08-02T00:00:00Z',
        })),
      })
    }
    if (path.endsWith('/resend') && request.method() === 'POST') {
      const email = decodeURIComponent(path.split('/').at(-2) ?? '').toLowerCase()
      const delivery = state.resendDeliveries[email] ?? 'sent'
      const invitation = state.invitations.find((candidate) => candidate.email.toLowerCase() === email)
      // Only a pending invitation in this workspace can be resent; every other
      // email receives the same not-found answer.
      if (!invitation) return route.fulfill(notFound)
      if (state.staleInvitations.includes(email)) {
        state.invitations = state.invitations.filter((candidate) => candidate !== invitation)
        return route.fulfill(notFound)
      }
      return route.fulfill({
        json: {
          email,
          role: invitation.role,
          delivery,
          ...(delivery === 'fallback' ? { sign_in_url: `https://conveyor.example/sign-in/${email}` } : {}),
        },
      })
    }
    if (path.startsWith('/v1/workspaces/demo/invitations/') && request.method() === 'DELETE') {
      const email = decodeURIComponent(path.split('/').pop() ?? '')
      state.invitations = state.invitations.filter((invitation) => invitation.email !== email)
      return route.fulfill({ status: 204, body: '' })
    }
    // The operator's General tab reads the Companion connections and roster.
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    return route.fulfill({ json: [] })
  })
}

async function openMembers(page: Page, role: 'operator' | 'member' | 'viewer') {
  await page.goto('/w/demo/workspace')
  if (role === 'operator') await page.getByRole('tab', { name: 'Members' }).click()
}

test('an operator invites a member, sees the pending invitation, and revokes it', async ({ page }) => {
  const state = membershipDefaults()
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  await expect(page.getByText('Ada Owner')).toBeVisible()
  await expect(page.getByText('Bo Member')).toBeVisible()
  await expect(page.getByText('No pending invitations.')).toBeVisible()

  const form = page.getByRole('form', { name: 'Invite a member' })
  await form.getByLabel('Email address').fill('invited@example.test')
  await form.getByLabel('Role').selectOption('viewer')
  await form.getByRole('button', { name: 'Invite' }).click()

  await expect(page.getByText('invited@example.test')).toBeVisible()
  await expect(page.getByText('Invited by Ada Owner')).toBeVisible()

  await page.getByRole('button', { name: 'Resend' }).click()
  await expect(page.getByText('Invitation sent')).toBeVisible()

  await page.getByRole('button', { name: 'Revoke' }).click()
  await expect(page.getByText('No pending invitations.')).toBeVisible()
  await expect(page.getByText('invited@example.test')).toHaveCount(0)
})

test('an operator has no member sign-in control and resends pending invitations for sent and fallback delivery', async ({
  page,
}) => {
  const state = membershipDefaults()
  state.invitations.push(
    { email: 'sent@example.test', role: 'viewer', invited_by_display_name: 'Ada Owner' },
    { email: 'fallback@example.test', role: 'executor', invited_by_display_name: 'Ada Owner' },
  )
  state.resendDeliveries['fallback@example.test'] = 'fallback'
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  await expect(page.getByText('Bo Member')).toBeVisible()
  await expect(page.getByRole('button', { name: /Send sign-in link/ })).toHaveCount(0)

  await page.getByText('sent@example.test').locator('../..').getByRole('button', { name: 'Resend' }).click()
  await expect(page.getByText('Invitation sent')).toBeVisible()
  await expect(page.getByText('We sent a sign-in link by email.')).toBeVisible()
  await page.getByRole('button', { name: 'Dismiss' }).click()

  await page.getByText('fallback@example.test').locator('../..').getByRole('button', { name: 'Resend' }).click()
  await expect(page.getByText('Invitation ready to share')).toBeVisible()
  await expect(page.getByText('https://conveyor.example/sign-in/fallback@example.test')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Copy invitation link' })).toBeVisible()
})

test('a resend for an invitation already revoked or accepted shows the refusal and no link', async ({ page }) => {
  const state = membershipDefaults()
  state.invitations.push({ email: 'stale@example.test', role: 'viewer', invited_by_display_name: 'Ada Owner' })
  state.staleInvitations.push('stale@example.test')
  state.resendDeliveries['stale@example.test'] = 'fallback'
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  await page.getByRole('button', { name: 'Resend' }).click()
  await expect(
    page.getByText('That invitation is no longer pending. It may have been revoked or accepted.'),
  ).toBeVisible()
  await expect(page.getByText('No pending invitations.')).toBeVisible()
  await expect(page.getByRole('button', { name: /Copy/ })).toHaveCount(0)
  await expect(page.getByText(/https:\/\/conveyor\.example\/sign-in/)).toHaveCount(0)
})

test('granting a role to an existing account records the membership without a sign-in link', async ({ page }) => {
  const state = membershipDefaults()
  state.accounts.push({ user_id: 'usr_elsewhere', email: 'elsewhere@example.test', display_name: 'Cy Elsewhere' })
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  const form = page.getByRole('form', { name: 'Invite a member' })
  await form.getByLabel('Email address').fill('Elsewhere@Example.test')
  await form.getByLabel('Role').selectOption('executor')
  await form.getByRole('button', { name: 'Invite' }).click()

  await expect(page.getByText('Member added')).toBeVisible()
  await expect(
    page.getByText('elsewhere@example.test already has an account and now has the Executor role in this workspace.'),
  ).toBeVisible()
  await expect(page.getByText('Cy Elsewhere')).toBeVisible()
  await expect(page.getByText('No pending invitations.')).toBeVisible()
  await expect(page.getByRole('button', { name: /Copy/ })).toHaveCount(0)
  await expect(page.getByRole('status').filter({ hasText: 'Member added' })).not.toContainText(/link/i)
})

test('inviting an existing member with a different role is presented as a role change', async ({ page }) => {
  const state = membershipDefaults()
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  const form = page.getByRole('form', { name: 'Invite a member' })
  await form.getByLabel('Email address').fill('MEMBER@EXAMPLE.TEST')
  await form.getByLabel('Role').selectOption('maintainer')
  await expect(form.getByText(/Role change: member@example.test already has the Contributor role/)).toBeVisible()
  await form.getByRole('button', { name: 'Change role' }).click()

  await expect(page.getByText('Role updated')).toBeVisible()
  await expect(page.getByText('member@example.test changed from Contributor to Maintainer.')).toBeVisible()
  await expect(page.getByRole('button', { name: /Copy/ })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Resend' })).toHaveCount(0)
  const memberRow = page.getByText('Bo Member').locator('../..')
  await expect(memberRow.getByText('Maintainer', { exact: true })).toBeVisible()
})

test('a sole-operator role-change refusal names the existing account and attempted roles', async ({ page }) => {
  const state = { ...membershipDefaults(), soleOperator: true }
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  const form = page.getByRole('form', { name: 'Invite a member' })
  await form.getByLabel('Email address').fill('owner@example.test')
  await form.getByLabel('Role').selectOption('contributor')
  await expect(form.getByText(/already has the Operator role/)).toBeVisible()
  await form.getByRole('button', { name: 'Change role' }).click()

  await expect(form.getByText(/account already exists as owner@example.test with the Operator role/)).toBeVisible()
  await expect(form.getByText(/attempted role change to Contributor was refused/)).toBeVisible()
  await expect(form.getByText(/Grant another member the Operator role first/)).toBeVisible()
})

test('an operator can invite executors and maintainers and sees their role labels', async ({ page }) => {
  const state = membershipDefaults()
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  const form = page.getByRole('form', { name: 'Invite a member' })
  for (const [email, role, label] of [
    ['executor@example.test', 'executor', 'Executor'],
    ['maintainer@example.test', 'maintainer', 'Maintainer'],
  ] as const) {
    await form.getByLabel('Email address').fill(email)
    await form.getByLabel('Role').selectOption(role)
    await form.getByRole('button', { name: 'Invite' }).click()
    const invitation = page.getByText(email).locator('../..')
    await expect(invitation).toBeVisible()
    await expect(invitation.getByText(label, { exact: true })).toBeVisible()
  }
})

test('a signed-in viewer sees the workspace and role but no mutation affordances', async ({ page }) => {
  const state = membershipDefaults()
  state.members.push({
    user_id: 'usr_viewer',
    email: 'viewer@example.test',
    display_name: 'Vi Viewer',
    role: 'viewer',
  })
  await mockWorkspace(page, 'viewer', state)
  await openMembers(page, 'viewer')

  await expect(page.getByText('Vi Viewer')).toBeVisible()
  await expect(page.getByText('Viewer', { exact: true })).toBeVisible()
  await expect(page.getByText('View only')).toBeVisible()
  await expect(page.getByRole('form', { name: 'Invite a member' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /Remove Vi Viewer/ })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /Send sign-in link/ })).toHaveCount(0)

  await page.goto('/w/demo/tasks')
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByRole('heading', { name: 'Tasks', exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'New task' })).toHaveCount(0)
  await page.goto('/w/demo/inbox')
  await expect(page.getByRole('button', { name: 'Confirm' })).toHaveCount(0)
})

test('revoking the last operator explains what to do instead', async ({ page }) => {
  const state = { ...membershipDefaults(), soleOperator: true }
  await mockWorkspace(page, 'operator', state)
  await openMembers(page, 'operator')

  await page.getByRole('button', { name: 'Remove Ada Owner' }).click()
  await expect(page.getByText(/Make someone else an operator first/)).toBeVisible()
  await expect(page.getByText('Ada Owner')).toBeVisible()
})

test('a member sees the roster read-only, with no management controls', async ({ page }) => {
  const state = membershipDefaults()
  await mockWorkspace(page, 'member', state)
  await openMembers(page, 'member')

  await expect(page.getByText('Ada Owner')).toBeVisible()
  await expect(page.getByText('Bo Member')).toBeVisible()
  await expect(page.getByText('View only')).toBeVisible()
  await expect(page.getByRole('form', { name: 'Invite a member' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Remove Ada Owner' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /Send sign-in link/ })).toHaveCount(0)
  await expect(page.getByText('Pending invitations')).toHaveCount(0)
})

test('a token secret is shown once, is never re-rendered, and the token can be revoked', async ({ page }) => {
  const secret = `cv_pat_${crypto.randomUUID()}`
  const refusal = 'Conveyor refused the second token.'
  let issueRequests = 0
  const tokens: Array<{
    id: string
    user_id: string
    label: string
    deployment_credential: boolean
    created_at: string
    last_used_at?: string
    revoked_at?: string
  }> = [
    {
      id: 'pat_deployment',
      user_id: 'usr_owner',
      label: 'legacy API token',
      deployment_credential: true,
      created_at: '2026-07-31T00:00:00Z',
    },
    {
      id: 'pat_existing',
      user_id: 'usr_owner',
      label: 'Laptop CLI',
      deployment_credential: false,
      created_at: '2026-08-01T00:00:00Z',
      last_used_at: '2026-08-10T00:00:00Z',
    },
  ]
  const deleteRequests: string[] = []
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-theme', 'dark')
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/tokens' && request.method() === 'GET') return route.fulfill({ json: tokens })
    if (path === '/v1/tokens' && request.method() === 'POST') {
      issueRequests += 1
      if (issueRequests > 1) return route.fulfill({ status: 422, json: { error: 'token_refused', message: refusal } })
      const body = request.postDataJSON() as { label: string }
      const created = {
        id: 'pat_new',
        user_id: 'usr_owner',
        label: body.label,
        deployment_credential: false,
        created_at: '2026-08-13T00:00:00Z',
      }
      tokens.push(created)
      // Only the issuance response carries the value; the listing never does.
      return route.fulfill({ status: 201, json: { ...created, value: secret } })
    }
    if (path.startsWith('/v1/tokens/') && request.method() === 'DELETE') {
      const id = decodeURIComponent(path.split('/').pop() ?? '')
      deleteRequests.push(id)
      for (const item of tokens) if (item.id === id) item.revoked_at = '2026-08-13T01:00:00Z'
      return route.fulfill({ status: 204, body: '' })
    }
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/settings')
  await openSettingsRow(page, 'Access tokens')
  const card = page.getByRole('form', { name: 'Create an access token' })
  await expect(page.getByText('Laptop CLI')).toBeVisible()
  await expect(page.getByText(/Last used/)).toBeVisible()
  const deploymentBadge = page.getByText('Deployment credential')
  await expect(deploymentBadge).toBeVisible()
  await expect(deploymentBadge).toHaveAttribute('title', 'The CONVEYOR_API_TOKEN mapping created at first boot.')

  await page.getByRole('button', { name: 'Revoke legacy API token' }).click()
  const deploymentDialog = page.getByRole('dialog', { name: 'Revoke deployment credential' })
  await expect(deploymentDialog).toContainText('blocks the next conveyord start')
  await expect(deploymentDialog).toContainText('Remove or change the environment variable')
  await expect(deploymentDialog).toContainText('rotate CONVEYOR_API_TOKEN and restart instead')
  const confirmation = deploymentDialog.getByLabel(/Type REVOKE DEPLOYMENT CREDENTIAL/)
  const confirmRevoke = deploymentDialog.getByRole('button', { name: 'Revoke deployment credential' })
  await expect(confirmRevoke).toBeDisabled()
  await confirmation.fill('REVOKE')
  await confirmation.press('Enter')
  expect(deleteRequests).toEqual([])
  await expect(confirmRevoke).toBeDisabled()
  await confirmation.fill('REVOKE DEPLOYMENT CREDENTIAL')
  await confirmRevoke.click()
  await expect(deploymentDialog).toHaveCount(0)
  expect(deleteRequests).toEqual(['pat_deployment'])

  // Reads both caches through the dev server's browser cache hook, and both
  // browser storage areas. JSON drops an Error's message and stack, so the
  // replacer spells them out (component-web-dashboard, rule 6).
  const readCaches = () =>
    page.evaluate(() => {
      type Entry = { state: { status: string }; options: { mutationKey?: unknown; scope?: unknown; meta?: unknown } }
      type Client = {
        getQueryCache(): { getAll(): Array<Entry & { queryKey: unknown }> }
        getMutationCache(): { getAll(): Array<Entry & { mutationId: number }> }
      }
      const client = (window as unknown as { __conveyorQueryClient?: Client }).__conveyorQueryClient
      const text = (value: unknown) =>
        JSON.stringify(value, (_key, item) =>
          item instanceof Error ? { ...item, name: item.name, message: item.message, stack: item.stack } : item,
        ) ?? ''
      const queries = client?.getQueryCache().getAll() ?? []
      const mutations = client?.getMutationCache().getAll() ?? []
      return {
        hook: client !== undefined,
        queries: queries.length,
        mutations: mutations.length,
        issues: mutations
          .filter((item) => text(item.options.mutationKey) === '["issue-personal-access-token"]')
          .map((item) => ({ id: item.mutationId, status: item.state.status })),
        contents: {
          'query keys': text(queries.map((item) => item.queryKey)),
          'query state and data': text(queries.map((item) => item.state)),
          'mutation keys': text(mutations.map((item) => item.options.mutationKey)),
          'mutation state, data and variables': text(mutations.map((item) => item.state)),
          'mutation scope and meta': text(mutations.map((item) => [item.options.scope, item.options.meta])),
          localStorage: text(Object.entries(localStorage)),
          sessionStorage: text(Object.entries(sessionStorage)),
        },
      }
    })
  // Reads once and never polls: a poll could wait until a leaked value is gone.
  const expectNoSecret = async (moment: string, issues: Array<{ id: number; status: string }>) => {
    const caches = await readCaches()
    expect(caches.hook, `${moment}: the browser cache hook exists`).toBe(true)
    expect(caches.queries, `${moment}: the query cache holds entries`).toBeGreaterThan(0)
    expect(caches.mutations, `${moment}: the mutation cache holds entries`).toBeGreaterThan(0)
    expect(caches.issues, `${moment}: the mutation cache holds each issue`).toEqual(issues)
    for (const [place, content] of Object.entries(caches.contents))
      expect(content.includes(secret), `${moment}: ${place} must not hold the token value`).toBe(false)
  }

  const before = await readCaches()
  expect(before.hook, 'the browser cache hook exists').toBe(true)
  expect(before.queries, 'the query cache holds entries').toBeGreaterThan(0)
  expect(before.issues).toEqual([])

  await card.getByLabel('Token name').fill('Release runner')
  await card.getByRole('button', { name: 'Create token' }).click()

  await expect(page.getByText('Copy your token now — it will not be shown again.')).toBeVisible()
  await expect(page.getByText(secret)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Copy token' })).toBeVisible()

  // The issue settles only after its token list invalidation.
  await expect
    .poll(async () => (await readCaches()).issues.map((item) => item.status), { message: 'the issue settles' })
    .toEqual(['success'])
  const [issued] = (await readCaches()).issues
  await expectNoSecret('while the value shows', [issued])

  // A refused second issue shows its error and leaves the first value alone.
  await card.getByLabel('Token name').fill('Second runner')
  await card.getByRole('button', { name: 'Create token' }).click()
  await expect
    .poll(async () => (await readCaches()).issues.map((item) => item.status), { message: 'the second issue settles' })
    .toEqual(['success', 'error'])
  const refused = (await readCaches()).issues[1]
  expect(refused.id).not.toBe(issued.id)
  await expect(card.getByText(refusal)).toBeVisible()
  await expect(page.getByText(secret), 'the first value stays after a refusal').toBeVisible()
  await expect(page.getByRole('button', { name: 'Copy token' })).toBeVisible()
  await expectNoSecret('after the refused second issue', [issued, refused])

  await page.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByText(secret)).toHaveCount(0)
  await expect(page.getByText('Release runner')).toBeVisible()
  await expectNoSecret('after Done', [issued, refused])

  // Leaving inside the app keeps the query client, which a reload replaces.
  const navigation = page.getByRole('navigation', { name: 'Primary' })
  await navigation.getByRole('link', { name: 'Tasks', exact: true }).click()
  await expect(page).toHaveURL(/\/w\/demo\/$/)
  await expect(page.locator('[data-settings-row]')).toHaveCount(0)
  await expectNoSecret('after leaving Settings', [issued, refused])
  await navigation.getByRole('link', { name: 'Settings', exact: true }).click()
  await openSettingsRow(page, 'Access tokens')
  await expect(page.getByText('Release runner')).toBeVisible()
  await expect(page.getByText(secret)).toHaveCount(0)

  // A reload proves the value was never persisted anywhere the surface reads.
  await page.reload()
  await openSettingsRow(page, 'Access tokens')
  await expect(page.getByText('Release runner')).toBeVisible()
  await expect(page.getByText(secret)).toHaveCount(0)

  await page.getByRole('button', { name: 'Revoke Release runner' }).click()
  await expect(page.getByRole('dialog', { name: 'Revoke deployment credential' })).toHaveCount(0)
  expect(deleteRequests).toEqual(['pat_deployment', 'pat_new'])
  await expect(page.getByText('Revoked')).toHaveCount(2)
  await expect(page.getByText(secret)).toHaveCount(0)
})

// The closed Access tokens row on Settings counts the tokens that are not
// revoked and names their latest use. A new token value that the person has
// not dismissed stays in component state while the row is closed, and the
// closed row says that it waits (component-web-dashboard invariant 26).
test('the closed tokens row counts active tokens, says when there is none, and keeps a new value', async ({ page }) => {
  const state = await mockSettingsPage(page)
  state.tokens = state.tokens.map((item) => ({ ...item, revoked_at: '2026-11-01T00:00:00Z' }))
  await page.goto('/w/demo/settings')
  const header = settingsRowHeader(page, 'Access tokens')
  await expect(header).toContainText('You have no access token.')

  const region = await openSettingsRow(page, 'Access tokens')
  const form = region.getByRole('form', { name: 'Create an access token' })
  await form.getByLabel('Token name').fill('Release runner')
  await form.getByRole('button', { name: 'Create token' }).click()
  await expect(region.getByText(issuedTokenValue)).toBeVisible()

  // Closing the row hides the value and keeps it until Done.
  await header.click()
  await expect(page.getByText(issuedTokenValue)).toBeHidden()
  await expect(header).not.toContainText(issuedTokenValue)
  await expect(header).toContainText('Open this row to copy your new token.')
  await expect(header).toContainText('1 token · Never used')
  await openSettingsRow(page, 'Access tokens')
  await expect(region.getByText(issuedTokenValue)).toBeVisible()
  await region.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByText(issuedTokenValue)).toHaveCount(0)
  await header.click()
  await expect(header).not.toContainText('Open this row to copy your new token.')
  // The value reached no browser storage.
  const stored = await page.evaluate(() => JSON.stringify({ ...localStorage, ...sessionStorage }))
  expect(stored).not.toContain(issuedTokenValue)
})

test('the welcome page opens the Access tokens row and leaves the other rows closed', async ({ page }) => {
  await mockSettingsPage(page)
  await page.goto('/w/demo/settings?welcome=true')
  await expect(page.getByText('Welcome to Conveyor')).toBeVisible()
  await expect(settingsRowHeader(page, 'Access tokens')).toHaveAttribute('aria-expanded', 'true')
  await expect(page.getByRole('form', { name: 'Create an access token' })).toBeVisible()
  for (const title of ['Profile', 'Password', 'Connect a coding agent', 'Stage preferences', 'GitHub App'])
    await expect(settingsRowHeader(page, title)).toHaveAttribute('aria-expanded', 'false')

  await page.goto('/w/demo/settings')
  await expect(settingsRowHeader(page, 'Access tokens')).toHaveAttribute('aria-expanded', 'false')
})

// component-stage-preferences v2, Verification; req-stage-preferences AC-2.1:
// the closed Stage preferences row states every stage and review seat, and the
// opened card shows the saved set, at 375 px and at a desktop width.
for (const width of [375, 1280]) {
  test(`the stage preferences card shows the saved set at ${width} px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 1600 })
    await mockSettingsPage(page)
    await page.goto('/w/demo/settings')
    const header = settingsRowHeader(page, 'Stage preferences')
    await expect(header).toHaveAttribute('aria-expanded', 'false')
    for (const line of [
      'Plan: codex · gpt-6.1-sol · medium',
      'Implement: claude-code · claude-opus-5-5 · high',
      'Verify: claude-code · claude-sonnet-5-5',
      'Risk: claude-code · claude-haiku-5-5 · low',
      'Review primary: claude-code · claude-opus-5-5 · high',
      'Review seat 1: codex · gpt-6.1-sol · high',
      'Review seat 2: claude-code · claude-fable-5-2',
      'They apply in every workspace.',
    ])
      await expect(header).toContainText(line)

    await openSettingsRow(page, 'Stage preferences')
    const form = page.getByRole('form', { name: 'Edit stage preferences' })
    const sections = await form
      .getByRole('region')
      .evaluateAll((regions) => regions.map((region) => region.getAttribute('aria-label')))
    expect(sections).toEqual(['Plan stage', 'Implement stage', 'Verify stage', 'Risk stage', 'Review stage'])
    await expect(page.getByLabel('Plan model', { exact: true })).toHaveValue(settingsStages.plan.model)
    await expect(page.getByLabel('Risk effort', { exact: true })).toHaveValue(settingsStages.risk.effort)
    await expect(page.getByRole('button', { name: 'Save stage preferences' })).toBeDisabled()
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
    )
    expect(overflow).toBeLessThanOrEqual(0)
  })
}
