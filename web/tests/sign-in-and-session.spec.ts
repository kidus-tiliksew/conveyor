import { type Browser, expect, type Page, type Route, test } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { openSettingsRow } from './helpers/settings'

const invitationToken = 'cv_signin_invite-once'
const invitationURL = `/sign-in#token=${invitationToken}`

test('an invitation opens a scoped session, guides first token setup, and signs out safely', async ({ page }) => {
  let sessionActive = true
  let sessionRole: 'operator' | 'member' | 'none' = 'operator'
  let invitationUsed = false
  let sessionMutationProved = false
  let profileMutationProved = false
  let passwordMutationProved = false
  let workspaceOpenedBeforeCompletion = false
  let displayName = 'New Member'
  let signOutProved = false
  const invitations: string[] = []
  const issuedTokens: Array<{ id: string; user_id: string; label: string; created_at: string }> = []
  const requestedURLs: string[] = []

  page.on('request', (request) => requestedURLs.push(request.url()))

  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
  })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const authorization = request.headers().authorization ?? ''
    const isOperator = sessionActive && sessionRole === 'operator'
    const isMemberSession = sessionActive && sessionRole === 'member'

    if (path === '/v1/sign-in/redeem' && request.method() === 'POST') {
      const body = request.postDataJSON() as { token: string }
      if (body.token !== invitationToken || invitationUsed) {
        return route.fulfill({ status: 401, body: 'invalid or expired sign-in link' })
      }
      invitationUsed = true
      sessionActive = true
      sessionRole = 'member'
      return route.fulfill({
        status: 200,
        headers: { 'Set-Cookie': 'conveyor_session=session-one; Path=/v1; HttpOnly; SameSite=Strict' },
        json: {
          user: { id: 'usr_invited', email: 'new@example.test', display_name: 'New Member' },
          expires_at: '2026-08-14T00:00:00Z',
          onboarding_required: true,
        },
      })
    }
    if (path === '/v1/me' && request.method() === 'PUT') {
      const body = request.postDataJSON() as { display_name: string }
      profileMutationProved =
        isMemberSession &&
        request.headers()['x-conveyor-csrf'] === '1' &&
        request.headers().origin === url.origin &&
        authorization === ''
      displayName = body.display_name.trim()
      return route.fulfill({
        json: { id: 'usr_invited', email: 'new@example.test', display_name: displayName, can_create_workspaces: false },
      })
    }
    if (path === '/v1/password' && request.method() === 'POST') {
      const body = request.postDataJSON() as { current_password: string; new_password: string }
      passwordMutationProved =
        isMemberSession &&
        request.headers()['x-conveyor-csrf'] === '1' &&
        request.headers().origin === url.origin &&
        authorization === '' &&
        body.current_password === '' &&
        body.new_password.length >= 12
      return route.fulfill({ status: 204, body: '' })
    }
    if (path === '/v1/sign-out' && request.method() === 'POST') {
      signOutProved =
        request.headers()['x-conveyor-csrf'] === '1' && request.headers().origin === url.origin && authorization === ''
      sessionActive = false
      sessionRole = 'none'
      return route.fulfill({
        status: 204,
        headers: { 'Set-Cookie': 'conveyor_session=; Path=/v1; Max-Age=0; HttpOnly; SameSite=Strict' },
        body: '',
      })
    }
    if (path === '/v1/workspaces') {
      if (sessionRole === 'member' && (!profileMutationProved || !passwordMutationProved)) {
        workspaceOpenedBeforeCompletion = true
      }
      if (isOperator)
        return route.fulfill({
          json: [
            { id: 'demo', name: 'Demo' },
            { id: 'private', name: 'Private' },
          ],
        })
      if (isMemberSession) return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
      return route.fulfill({ status: 401, body: 'unauthorized' })
    }
    if (path === '/v1/workspaces/demo/members' && request.method() === 'GET') {
      return route.fulfill({
        json: isOperator
          ? [{ user_id: 'usr_owner', email: 'owner@example.test', display_name: 'Ada Owner', role: 'operator' }]
          : [{ user_id: 'usr_invited', email: 'new@example.test', display_name: displayName, role: 'contributor' }],
      })
    }
    if (path === '/v1/workspaces/demo/members' && request.method() === 'POST') {
      const body = request.postDataJSON() as { email: string; role: 'contributor' }
      invitations.push(body.email)
      return route.fulfill({
        status: 201,
        json: {
          email: body.email,
          role: body.role,
          delivery: 'fallback',
          sign_in_url: `${url.origin}${invitationURL}`,
        },
      })
    }
    if (path === '/v1/workspaces/demo/invitations' && request.method() === 'GET') {
      return route.fulfill({
        json: invitations.map((email) => ({
          workspace_id: 'demo',
          email,
          role: 'contributor',
          invited_by: 'usr_owner',
          invited_by_display_name: 'Ada Owner',
          created_at: '2026-08-13T00:00:00Z',
        })),
      })
    }
    if (path.endsWith('/resend') && request.method() === 'POST') {
      return route.fulfill({
        json: {
          email: 'new@example.test',
          role: 'contributor',
          delivery: 'fallback',
          sign_in_url: `${url.origin}/sign-in#token=cv_signin_invite-reissued`,
        },
      })
    }
    if (path === '/v1/tokens' && request.method() === 'GET') return route.fulfill({ json: issuedTokens })
    if (path === '/v1/tokens' && request.method() === 'POST') {
      sessionMutationProved =
        isMemberSession &&
        request.headers()['x-conveyor-csrf'] === '1' &&
        request.headers().origin === url.origin &&
        authorization === ''
      const body = request.postDataJSON() as { label: string }
      const created = {
        id: 'pat_first',
        user_id: 'usr_invited',
        label: body.label,
        created_at: '2026-08-13T01:00:00Z',
      }
      issuedTokens.push(created)
      return route.fulfill({ status: 201, json: { ...created, value: 'cv_pat_first-secret' } })
    }
    if (path === '/v1/workspace') {
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 2, database: 'postgres', repos: [] } })
    }
    if (path === '/v1/me') {
      return route.fulfill({
        json: callerIdentity(
          isOperator
            ? { id: 'usr_owner', email: 'owner@example.test', display_name: 'Ada Owner', role: 'operator' }
            : { id: 'usr_invited', email: 'new@example.test', display_name: displayName, role: 'contributor' },
          route.request(),
        ),
      })
    }
    // The operator's General tab reads the Companion connections and roster.
    if (path === '/v1/workspaces/demo/companions') return route.fulfill({ json: { companions: [] } })
    if (path === '/v1/workspaces/demo/companions/agents') return route.fulfill({ json: { agents: [] } })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })

  await page.goto('/w/demo/workspace')
  await expect(page.getByLabel('Switch to Private')).toBeVisible()
  const invite = page.getByRole('form', { name: 'Invite a member' })
  await invite.getByLabel('Email address').fill('new@example.test')
  await invite.getByRole('button', { name: 'Invite' }).click()
  await expect(page.getByText('Invitation ready to share')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Copy invitation link' })).toBeVisible()
  await page.getByRole('button', { name: 'Dismiss' }).click()
  await expect(page.getByRole('button', { name: 'Copy invitation link' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Resend' })).toBeVisible()

  await page.goto(invitationURL)
  await expect(page).toHaveURL('/onboarding')
  expect(requestedURLs.filter((requestedURL) => requestedURL.includes('cv_signin_'))).toEqual([])
  const onboarding = page.getByRole('form', { name: 'Complete your profile' })
  await expect(onboarding.getByLabel('Display name')).toHaveValue('New Member')
  await onboarding.getByLabel('Display name').fill('Chosen Member')
  await onboarding.getByLabel('New password', { exact: true }).fill('first-password-value')
  await onboarding.getByLabel('Confirm new password').fill('first-password-value')
  await onboarding.getByRole('button', { name: 'Complete setup' }).click()
  await expect(page).toHaveURL('/w/demo/')
  expect(profileMutationProved).toBe(true)
  expect(passwordMutationProved).toBe(true)
  expect(workspaceOpenedBeforeCompletion).toBe(false)
  await expect(page.getByLabel('Switch to Demo')).toBeVisible()
  await expect(page.getByLabel('Switch to Private')).toHaveCount(0)
  await expect.poll(() => page.evaluate(() => sessionStorage.getItem('conveyor-token'))).toBeNull()

  await page.goto('/w/demo/workspace')
  await expect(page.getByText('Chosen Member')).toBeVisible()
  await page.goto('/w/demo/settings')
  await openSettingsRow(page, 'Access tokens')

  const tokenForm = page.getByRole('form', { name: 'Create an access token' })
  await tokenForm.getByLabel('Token name').fill('My laptop')
  await tokenForm.getByRole('button', { name: 'Create token' }).click()
  await expect(page.getByText('cv_pat_first-secret')).toBeVisible()
  expect(sessionMutationProved).toBe(true)

  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('heading', { name: 'Sign in to Conveyor' })).toBeVisible()
  expect(signOutProved).toBe(true)

  await page.goto(invitationURL)
  await expect(page.getByRole('heading', { name: 'This link no longer works' })).toBeVisible()
  await expect(page.getByRole('alert')).toContainText('Ask your operator to issue')
  await expect(page.getByLabel('Operator token')).toHaveCount(0)
})

test('a returning user signs in with a password and resets it through an operator link', async ({ page }) => {
  let password = 'first-password-value'
  let displayName = 'Returning User'
  let sessionActive = false
  let linkEstablished = false
  let passwordSignInProved = false
  let passwordMutationProved = false

  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const body = request.postDataJSON() as Record<string, string> | null

    if (path === '/v1/sign-in/password' && request.method() === 'POST') {
      passwordSignInProved =
        request.headers()['x-conveyor-csrf'] === '1' &&
        request.headers().origin === url.origin &&
        !request.headers().authorization
      if (body?.email !== 'returning@example.test' || body.password !== password) {
        return route.fulfill({ status: 401, body: 'invalid email or password\n' })
      }
      sessionActive = true
      linkEstablished = false
      return route.fulfill({
        status: 200,
        headers: { 'Set-Cookie': 'conveyor_session=password-session; Path=/v1; HttpOnly; SameSite=Strict' },
        json: { user: { id: 'usr_returning', email: body.email }, expires_at: '2026-08-28T00:00:00Z' },
      })
    }
    if (path === '/v1/sign-in/redeem' && request.method() === 'POST') {
      sessionActive = true
      linkEstablished = true
      return route.fulfill({
        status: 200,
        headers: { 'Set-Cookie': 'conveyor_session=link-session; Path=/v1; HttpOnly; SameSite=Strict' },
        json: {
          user: { id: 'usr_returning', email: 'returning@example.test', display_name: displayName },
          expires_at: '2026-08-28T00:00:00Z',
          onboarding_required: true,
        },
      })
    }
    if (path === '/v1/me' && request.method() === 'PUT') {
      displayName = body?.display_name?.trim() ?? displayName
      return route.fulfill({
        json: {
          id: 'usr_returning',
          email: 'returning@example.test',
          display_name: displayName,
          can_create_workspaces: false,
        },
      })
    }
    if (path === '/v1/password' && request.method() === 'POST') {
      passwordMutationProved =
        sessionActive &&
        request.headers()['x-conveyor-csrf'] === '1' &&
        request.headers().origin === url.origin &&
        !request.headers().authorization
      if (!linkEstablished && body?.current_password !== password) {
        return route.fulfill({ status: 401, body: 'current password is incorrect\n' })
      }
      password = body?.new_password ?? password
      return route.fulfill({ status: 204, body: '' })
    }
    if (path === '/v1/sign-out') {
      sessionActive = false
      return route.fulfill({
        status: 204,
        headers: { 'Set-Cookie': 'conveyor_session=; Path=/v1; Max-Age=0' },
        body: '',
      })
    }
    if (path === '/v1/workspaces') {
      return sessionActive
        ? route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
        : route.fulfill({ status: 401, body: 'unauthorized' })
    }
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 2, database: 'postgres', repos: [] } })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity(
          {
            id: 'usr_returning',
            email: 'returning@example.test',
            display_name: displayName,
            role: 'contributor',
          },
          route.request(),
        ),
      })
    if (path === '/v1/tokens') return route.fulfill({ json: [] })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, pending_proposal_count: 0 } } })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })

  await page.goto('/sign-in')
  await expect(page.getByText(/Locked out/)).toHaveCount(0)
  await expect(page.getByText(/conveyor user issue-link/)).toHaveCount(0)
  const signIn = page.getByRole('form', { name: 'Password sign-in' })
  await signIn.getByLabel('Email address').fill('returning@example.test')
  await signIn.getByLabel('Password').fill(password)
  await signIn.getByRole('button', { name: 'Sign in' }).click()
  await expect(page).toHaveURL('/w/demo/')
  expect(passwordSignInProved).toBe(true)

  await page.goto('/w/demo/settings')
  await openSettingsRow(page, 'Profile')
  await openSettingsRow(page, 'Password')
  const profileForm = page.getByRole('form', { name: 'Update profile' })
  // The loaded name first, so the typed name replaces it rather than racing it.
  await expect(profileForm.getByLabel('Display name')).toHaveValue('Returning User')
  await profileForm.getByLabel('Display name').fill('Renamed User')
  await profileForm.getByRole('button', { name: 'Save profile' }).click()
  await expect(page.getByText('Display name updated.')).toBeVisible()
  expect(displayName).toBe('Renamed User')
  const passwordForm = page.getByRole('form', { name: 'Update password' })
  // One sentence of description; the blank-current rule is a hint on its field.
  await expect(page.getByText('Use a password to sign in next time.')).toBeVisible()
  await expect(page.getByText('Set a password for returning sign-in.', { exact: false })).toHaveCount(0)
  await expect(passwordForm.getByLabel('Current password')).toHaveAccessibleDescription(
    'Leave blank if you just opened a sign-in link.',
  )
  await expect(passwordForm.getByLabel('New password', { exact: true })).toHaveAttribute(
    'placeholder',
    'At least 12 characters',
  )
  await passwordForm.getByLabel('Current password').fill(password)
  await passwordForm.getByLabel('New password', { exact: true }).fill('second-password-value')
  await passwordForm.getByLabel('Confirm new password').fill('second-password-value')
  await passwordForm.getByRole('button', { name: 'Update password' }).click()
  await expect(page.getByText('Password updated.')).toBeVisible()
  expect(passwordMutationProved).toBe(true)

  await page.getByRole('button', { name: 'Sign out' }).click()
  await page.goto('/sign-in#token=operator-reset-link')
  await expect(page).toHaveURL('/onboarding')
  const resetForm = page.getByRole('form', { name: 'Complete your profile' })
  await expect(resetForm.getByLabel('Display name')).toHaveValue('Renamed User')
  await resetForm.getByLabel('New password', { exact: true }).fill('reset-password-value')
  await resetForm.getByLabel('Confirm new password').fill('reset-password-value')
  await resetForm.getByRole('button', { name: 'Complete setup' }).click()
  await expect(page).toHaveURL('/w/demo/')
  expect(password).toBe('reset-password-value')
})

// The Settings Profile card's identity source, for the profile-field specs.
// `profile` is what the next `GET /v1/me` serves; `saved` records each
// `PUT /v1/me` display name.
async function routeProfile(page: Page) {
  const state = {
    profile: { display_name: 'Returning User', role: 'contributor' },
    identityReads: 0,
    saved: [] as string[],
  }
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 2, database: 'postgres', repos: [] } })
    if (path === '/v1/me' && request.method() === 'PUT') {
      const body = request.postDataJSON() as { display_name: string }
      state.saved.push(body.display_name)
      state.profile = { ...state.profile, display_name: body.display_name }
      return route.fulfill({
        json: { id: 'usr_returning', email: 'returning@example.test', display_name: body.display_name },
      })
    }
    if (path === '/v1/me') {
      state.identityReads += 1
      return route.fulfill({
        json: callerIdentity({ id: 'usr_returning', email: 'returning@example.test', ...state.profile }, request),
      })
    }
    if (path === '/v1/workspaces/demo/github-app') return route.fulfill({ json: { connected: false } })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, pending_proposal_count: 0 } } })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
  return state
}

test('a later identity read never overwrites a display name the user is editing', async ({ page }) => {
  const state = await routeProfile(page)
  await page.clock.install({ time: new Date('2026-10-30T12:00:00Z') })
  await page.goto('/w/demo/settings')
  await openSettingsRow(page, 'Profile')
  const field = page.getByRole('form', { name: 'Update profile' }).getByLabel('Display name')
  await expect(field).toHaveValue('Returning User')
  await field.fill('Renamed User')

  // The identity changes elsewhere: the next read serves another name and the
  // operator role, whose manage_workspace capability renders the GitHub App
  // card from the same identity entry. A window focus past the five-minute
  // freshness refetches it.
  state.profile = { display_name: 'Renamed Elsewhere', role: 'operator' }
  const reads = state.identityReads
  await page.clock.fastForward('05:01')
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange', { bubbles: true })))
  await expect.poll(() => state.identityReads).toBeGreaterThan(reads)
  // The card renders in the commit that delivers the new identity, so the
  // field below is read after the Profile card has rendered that identity.
  await expect(page.getByText('GitHub App', { exact: true })).toBeVisible()
  expect(await field.inputValue()).toBe('Renamed User')

  await page.getByRole('button', { name: 'Save profile' }).click()
  await expect(page.getByText('Display name updated.')).toBeVisible()
  expect(state.saved).toEqual(['Renamed User'])
  await expect(field).toHaveValue('Renamed User')
})

test('the display name field is never editable before it shows the loaded name', async ({ page }) => {
  await routeProfile(page)
  // Records the field's state at each commit that inserts or enables it, in
  // the commit's own task, before a later task can change the value.
  await page.addInitScript(() => {
    const states: Array<{ disabled: boolean; value: string }> = []
    Object.assign(window, { profileFieldStates: states })
    new MutationObserver(() => {
      const field = document.querySelector<HTMLInputElement>('form[aria-label="Update profile"] input')
      if (field) states.push({ disabled: field.disabled, value: field.value })
    }).observe(document, { subtree: true, childList: true, attributes: true, attributeFilter: ['disabled'] })
  })
  // The Board loads the identity first, so the Profile card mounts on the
  // cached read: the case where a field seeded after mount was editable while
  // empty, and a fill could interleave with the seed.
  await page.goto('/w/demo/')
  const settings = page
    .getByRole('navigation', { name: 'Primary' })
    .getByRole('link', { name: 'Settings', exact: true })
  await expect(settings).toBeVisible()
  await settings.click()
  await openSettingsRow(page, 'Profile')
  const field = page.getByRole('form', { name: 'Update profile' }).getByLabel('Display name')
  await expect(field).toHaveValue('Returning User')
  const states = await page.evaluate(
    () => (window as unknown as { profileFieldStates: Array<{ disabled: boolean; value: string }> }).profileFieldStates,
  )
  expect(states.length).toBeGreaterThan(0)
  expect(states.filter((state) => !state.disabled && state.value !== 'Returning User')).toEqual([])
})

// The shell signs out only when `/v1/workspaces` answers 401; any other failed
// read keeps a signed-in session where it is (component-web-dashboard;
// req-invitations-and-sign-in AC-4.3). Each answer in `failures` serves one
// workspace-list request in order; an empty queue serves the list.
type WorkspacesAnswer = 'abort' | number

async function routeSessionShell(page: Page, workspaces: Array<{ id: string; name: string }> = [demoWorkspace]) {
  const failures: WorkspacesAnswer[] = []
  const state = { workspaceReads: 0, failures }
  await page.addInitScript(() => {
    localStorage.setItem('conveyor-workspace', 'demo')
    // Query refetches on focus through `visibilitychange` and on reconnect
    // through `online`; the spec fires both without leaving the page.
    const target = window as unknown as Record<string, unknown>
    target.conveyorFocus = () => document.dispatchEvent(new Event('visibilitychange', { bubbles: true }))
    target.conveyorReconnect = () => {
      window.dispatchEvent(new Event('offline'))
      window.dispatchEvent(new Event('online'))
    }
  })
  await page.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === '/v1/workspaces') {
      state.workspaceReads++
      const answer = failures.shift()
      if (answer === 'abort') return route.abort('failed')
      if (answer !== undefined) return route.fulfill({ status: answer, body: `workspace list ${answer}` })
      return route.fulfill({ json: workspaces })
    }
    if (path === '/v1/workspace')
      return route.fulfill({ json: { workspace: 'demo', max_bounces: 2, database: 'postgres', repos: [] } })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity(
          { id: 'usr_session', email: 'session@example.test', display_name: 'Session User', role: 'contributor' },
          request,
        ),
      })
    if (path === '/v1/pending-proposals')
      return route.fulfill({ json: { items: [], attention: { total: 0, pending_proposal_count: 0 } } })
    if (isBoardLanePath(path)) return fulfillBoardLanes(route)
    return route.fulfill({ json: [] })
  })
  return state
}

const demoWorkspace = { id: 'demo', name: 'Demo' }

const focus = (page: Page) => page.evaluate(() => (window as unknown as { conveyorFocus: () => void }).conveyorFocus())
const reconnect = (page: Page) =>
  page.evaluate(() => (window as unknown as { conveyorReconnect: () => void }).conveyorReconnect())

// Ages the cached list past the five-second stale time so focus refetches it.
const ageWorkspaceList = (page: Page) => page.clock.runFor(5_001)

test('a failed workspace refetch keeps the signed-in page through its retries and recovers', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-10-16T10:45:00Z') })
  const shell = await routeSessionShell(page)
  await page.goto('/w/demo/settings')
  const heading = page.getByRole('heading', { name: 'Settings', level: 1 })
  const primaryNav = page.getByRole('navigation', { name: 'Primary' })
  await expect(heading).toBeVisible()
  await expect(primaryNav).toBeVisible()
  await expect.poll(() => shell.workspaceReads).toBe(1)

  // An aborted request, a 502, and a non-401 4xx: the first read and both
  // retries fail, one and then two seconds apart.
  shell.failures.push('abort', 502, 404)
  await ageWorkspaceList(page)
  await focus(page)
  await expect.poll(() => shell.workspaceReads).toBe(2)
  await expect(page).toHaveURL(/\/settings$/)
  await expect(heading).toBeVisible()
  await page.clock.runFor(1_000)
  await expect.poll(() => shell.workspaceReads).toBe(3)
  await expect(heading).toBeVisible()
  await page.clock.runFor(2_000)
  await expect.poll(() => shell.workspaceReads).toBe(4)

  // Retries are exhausted: the page and navigation stay, and no fourth retry runs.
  await page.clock.runFor(10_000)
  expect(shell.workspaceReads).toBe(4)
  await expect(page).toHaveURL(/\/settings$/)
  await expect(heading).toBeVisible()
  await expect(primaryNav).toBeVisible()
  await expect(page.getByText('Could not reach Conveyor')).toHaveCount(0)

  await focus(page)
  await expect.poll(() => shell.workspaceReads).toBe(5)
  await expect(page).toHaveURL(/\/settings$/)
  await expect(heading).toBeVisible()
})

test('an empty workspace list stays valid data through a failed refetch', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-10-16T10:45:00Z') })
  const shell = await routeSessionShell(page, [])
  await page.goto('/')
  const welcome = page.getByRole('heading', { name: 'Welcome to Conveyor' })
  await expect(welcome).toBeVisible()

  shell.failures.push(503, 503, 503)
  await ageWorkspaceList(page)
  await focus(page)
  await page.clock.runFor(3_000)
  await expect.poll(() => shell.workspaceReads).toBe(4)
  await expect(page).toHaveURL(/\/$/)
  await expect(welcome).toBeVisible()
  await expect(page.getByText('Could not reach Conveyor')).toHaveCount(0)
})

test('a first workspace read that keeps failing offers Retry in place instead of sign-in', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-10-16T10:45:00Z') })
  const shell = await routeSessionShell(page)
  shell.failures.push(503, 503, 503)
  await page.goto('/w/demo/settings')
  await expect(page.getByText('Opening Conveyor…')).toBeVisible()
  await expect.poll(() => shell.workspaceReads).toBe(1)
  await page.clock.runFor(1_000)
  await expect.poll(() => shell.workspaceReads).toBe(2)
  await expect(page.getByText('Opening Conveyor…')).toBeVisible()
  await page.clock.runFor(2_000)
  await expect.poll(() => shell.workspaceReads).toBe(3)

  const unreachable = page.getByRole('alert').filter({ hasText: 'Could not reach Conveyor' })
  await expect(unreachable).toBeVisible()
  await expect(page).toHaveURL(/\/settings$/)
  await page.clock.runFor(10_000)
  expect(shell.workspaceReads).toBe(3)

  const retry = unreachable.getByRole('button', { name: 'Retry' })
  await retry.focus()
  await page.keyboard.press('Enter')
  await expect.poll(() => shell.workspaceReads).toBe(4)
  await expect(page.getByRole('heading', { name: 'Settings', level: 1 })).toBeVisible()
  await expect(page).toHaveURL(/\/settings$/)
})

test('the Retry state fits a phone and recovers on focus and on reconnect', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.clock.install({ time: new Date('2026-10-16T10:45:00Z') })
  const shell = await routeSessionShell(page)
  const unreachable = page.getByRole('alert').filter({ hasText: 'Could not reach Conveyor' })
  const heading = page.getByRole('heading', { name: 'Settings', level: 1 })

  shell.failures.push(502, 502, 502)
  await page.goto('/w/demo/settings')
  await page.clock.runFor(3_000)
  await expect(unreachable).toBeVisible()
  await expect(unreachable.getByRole('button', { name: 'Retry' })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  await focus(page)
  await expect(heading).toBeVisible()
  expect(shell.workspaceReads).toBe(4)

  shell.failures.push('abort', 'abort', 'abort')
  await page.reload()
  await page.clock.runFor(3_000)
  await expect(unreachable).toBeVisible()
  const reads = shell.workspaceReads
  await reconnect(page)
  await expect(heading).toBeVisible()
  expect(shell.workspaceReads).toBe(reads + 1)
})

test('a workspace-list 401 signs out on first load and on refetch, without a retry', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-10-16T10:45:00Z') })
  const shell = await routeSessionShell(page)
  shell.failures.push(401)
  await page.goto('/w/demo/settings')
  await expect(page).toHaveURL(/\/sign-in$/)
  await expect(page.getByRole('form', { name: 'Password sign-in' })).toBeVisible()
  await page.clock.runFor(10_000)
  expect(shell.workspaceReads).toBe(1)

  await page.goto('/w/demo/settings')
  await expect(page.getByRole('heading', { name: 'Settings', level: 1 })).toBeVisible()
  await expect.poll(() => shell.workspaceReads).toBe(2)

  // A cached list does not keep a refused session in the shell.
  shell.failures.push(401)
  await ageWorkspaceList(page)
  await focus(page)
  await expect(page).toHaveURL(/\/sign-in$/)
  await expect(page.getByRole('form', { name: 'Password sign-in' })).toBeVisible()
  await page.clock.runFor(10_000)
  expect(shell.workspaceReads).toBe(3)
})

const signOutAlert = 'Could not sign out. Try again.'
const unreadableAnswer = 'Injected text read failure'

type SignOutAnswer = 'abort' | 'unreadable' | { status: number; body: string }

// What the page records about its own sign-out, from before the app starts.
interface SignOutProbe {
  document: string
  client?: QueryClient
  fetches: number
  unreadable: number
  outcomes: string[]
  added: string[]
  removed: string[]
  trace: string[]
}

type SignOutWindow = { __conveyorQueryClient: QueryClient; signOutProbe: SignOutProbe }

function watchSignOut(unreadable: string) {
  const probe: SignOutProbe = {
    document: `${performance.timeOrigin}-${Math.random()}`,
    fetches: 0,
    unreadable: 0,
    outcomes: [],
    added: [],
    removed: [],
    trace: [],
  }
  Object.assign(window, { signOutProbe: probe })
  localStorage.setItem('unrelated-choice', 'kept')
  sessionStorage.setItem('unrelated-draft', 'kept')
  const send = window.fetch
  window.fetch = async (input, init) => {
    const counted = String(input) === '/v1/sign-out'
    if (counted) probe.fetches++
    const response = await send(input, init)
    if (counted && response.headers.has('X-Unreadable')) {
      response.text = () => {
        probe.unreadable++
        return Promise.reject(new Error(unreadable))
      }
    }
    return response
  }
  const remove = Storage.prototype.removeItem
  Storage.prototype.removeItem = function (key) {
    probe.trace.push(`remove ${key}`)
    remove.call(this, key)
  }
}

// Subscribes to the caches before it seeds an entry that no page observes, so
// the seed itself proves that cache events arrive.
function seedSignOutCache(value: string) {
  const { __conveyorQueryClient: client, signOutProbe: probe } = window as unknown as SignOutWindow
  probe.client = client
  client.getQueryCache().subscribe((event) => {
    if (event.type === 'added') probe.added.push(event.query.queryHash)
    if (event.type === 'removed') probe.removed.push(event.query.queryHash)
  })
  client.getMutationCache().subscribe((event) => {
    if (event.type === 'updated' && (event.action.type === 'success' || event.action.type === 'error'))
      probe.outcomes.push(event.action.type)
  })
  const clear = client.clear.bind(client)
  client.clear = () => {
    probe.trace.push('clear')
    clear()
  }
  probe.trace = []
  client.setQueryData(['sign-out-seed'], value)
}

function readSignOutState() {
  const { __conveyorQueryClient: client, signOutProbe: probe } = window as unknown as SignOutWindow
  const cache = client.getQueryCache()
  const { client: first, ...counts } = probe
  return {
    ...counts,
    sameClient: client === first,
    fetching: client.isFetching(),
    local: { ...localStorage } as Record<string, string>,
    session: { ...sessionStorage } as Record<string, string>,
    list: client.getQueryData(['workspaces']),
    seed: client.getQueryData(['sign-out-seed']),
    seedObservers: cache.find({ queryKey: ['sign-out-seed'] })?.getObserversCount(),
    queries: cache
      .getAll()
      .map((query) => [query.queryHash, query.state.data] as const)
      .sort(([a], [b]) => (a < b ? -1 : 1)),
  }
}

// One browser with its own shell, cache and sign-out mock. Every sign-out
// request stays unanswered until the test answers it.
async function openSignOutPage(
  browser: Browser,
  baseURL: string | undefined,
  name: string,
  { phone = false, workspaces = [demoWorkspace] } = {},
) {
  const viewport = phone ? { width: 375, height: 812 } : { width: 1280, height: 800 }
  const context = await browser.newContext({ baseURL, viewport })
  const page = await context.newPage()
  const shell = await routeSessionShell(page, workspaces)
  await page.addInitScript(watchSignOut, unreadableAnswer)
  const posts: Array<{ method: string; proof?: string; authorization?: string }> = []
  const answered: SignOutAnswer[] = []
  const waiting: Array<(answer: SignOutAnswer) => Promise<void>> = []
  await page.route('**/v1/sign-out', async (route) => {
    const headers = route.request().headers()
    posts.push({
      method: route.request().method(),
      proof: headers['x-conveyor-csrf'],
      authorization: headers.authorization,
    })
    await new Promise<void>((done) => {
      waiting.push(async (answer) => {
        answered.push(answer)
        if (answer === 'abort') await route.abort('failed')
        else if (answer === 'unreadable') await route.fulfill({ status: 502, headers: { 'X-Unreadable': '1' } })
        else await route.fulfill(answer)
        done()
      })
    })
  })

  const primary = page.getByRole('navigation', { name: 'Primary' })
  const drawer = page.getByRole('dialog', { name: 'Navigation' })
  const opener = page.getByRole('button', { name: 'Open navigation' })
  const heading = page.getByRole('heading', { name: 'Settings', level: 1 })
  const button = primary.getByRole('button', { name: /^(Sign out|Signing out…)$/ })
  const alert = primary.getByRole('alert')
  const seed = `kept by ${name}`
  const read = () => page.evaluate(readSignOutState)
  const openDrawer = async () => {
    await opener.click()
    await expect(drawer.getByRole('navigation', { name: 'Primary' })).toBeVisible()
  }
  const closeDrawer = async () => {
    await page.keyboard.press('Escape')
    await expect(drawer).toHaveCount(0)
    await expect(opener).toBeFocused()
  }

  await page.goto('/w/demo/settings')
  await expect(heading).toBeVisible()
  if (phone) await openDrawer()
  await expect(button).toBeEnabled()
  await expect.poll(async () => (await read()).fetching).toBe(0)
  await page.evaluate(seedSignOutCache, seed)
  const first = await read()
  expect(first.added, `${name}: cache events arrive`).toEqual(['["sign-out-seed"]'])

  // Clicks twice in one turn, before the page can show the button as disabled.
  const click = async (label: string) => {
    const before = await read()
    await button.focus()
    const clicks = await button.evaluate((element: HTMLButtonElement) => {
      let seen = 0
      const count = () => seen++
      element.addEventListener('click', count)
      element.click()
      element.click()
      element.removeEventListener('click', count)
      return { seen, disabled: element.disabled }
    })
    expect(clicks, `${label}: both clicks reach an enabled button`).toEqual({ seen: 2, disabled: false })
    await expect.poll(() => waiting.length, `${label}: the request is held`).toBeGreaterThan(0)
    return before.fetches + 1
  }
  const expectHeld = async (label: string, requests: number) => {
    await expect.soft(button, `${label}: held button name`).toHaveAccessibleName('Signing out…')
    await expect.soft(button, `${label}: held button disabled`).toBeDisabled()
    await expect.soft(alert, `${label}: no old alert while held`).toHaveCount(0)
    await button.evaluate((element: HTMLButtonElement) => element.click())
    await expectRequests(label, requests)
  }
  const expectRequests = async (label: string, requests: number) => {
    expect.soft((await read()).fetches, `${label}: fetches started`).toBe(requests)
    expect.soft(posts, `${label}: requests sent`).toHaveLength(requests)
    stopOnFailure()
  }
  // The mutation's own end is the wait: only after it can a missing alert or
  // an unchanged address mean something.
  const answer = async (label: string, reply: SignOutAnswer) => {
    const { outcomes } = await read()
    await waiting.shift()?.(reply)
    await expect.poll(async () => (await read()).outcomes.length, `${label}: ends`).toBe(outcomes.length + 1)
    expect(answered.at(-1), `${label}: the mock answered`).toEqual(reply)
  }
  // What must hold before each click, so that a clear has something to clear.
  const expectReady = async (label: string) => {
    await expect.poll(async () => (await read()).fetching).toBe(0)
    const state = await read()
    expect(shell.workspaceReads, `${label}: the workspace list was read`).toBeGreaterThan(0)
    expect(state.local['conveyor-workspace'], label).toBe('demo')
    expect(state.list, label).toEqual(workspaces)
    expect(state.seed, label).toBe(seed)
    expect(state.seedObservers, `${label}: nothing observes the seed`).toBe(0)
    expect([state.sameClient, state.document], label).toEqual([true, first.document])
    return state
  }

  const refuse = async (reply: SignOutAnswer) => {
    const label = `${name}, ${typeof reply === 'string' ? reply : reply.status}`
    const before = await expectReady(label)
    const requests = await click(label)
    await expectHeld(label, requests)
    if (phone) {
      await closeDrawer()
      await openDrawer()
      await expectHeld(`${label}, reopened`, requests)
    }
    await answer(label, reply)
    const after = await read()
    await expect.soft(page, `${label}: workspace URL kept`).toHaveURL('/w/demo/settings')
    await expect.soft(heading, `${label}: page kept`).toBeVisible()
    await expect.soft(alert, `${label}: one exact alert`).toHaveText([signOutAlert])
    await expect.soft(alert.first(), `${label}: alert visible`).toBeVisible()
    expect.soft(after.local['conveyor-workspace'], `${label}: remembered workspace kept`).toBe('demo')
    expect.soft(after.local, `${label}: local storage kept`).toEqual(before.local)
    expect.soft(after.session, `${label}: session storage kept`).toEqual(before.session)
    expect.soft(after.list, `${label}: workspace list kept`).toEqual(workspaces)
    expect.soft(after.seed, `${label}: seeded entry kept`).toBe(seed)
    expect.soft(after.queries, `${label}: whole cache kept`).toEqual(before.queries)
    expect.soft(after.removed, `${label}: no cache removal`).toEqual([])
    expect.soft(after.trace, `${label}: nothing cleared`).toEqual([])
    expect.soft([after.sameClient, after.document], `${label}: same page`).toEqual([true, first.document])
    await expect.soft(button, `${label}: retry enabled`).toBeEnabled()
    await expect.soft(button, `${label}: retry name`).toHaveAccessibleName('Sign out')
    await expect.soft(button, `${label}: retry focused`).toBeFocused()
    await expectRequests(label, requests)
    if (phone) {
      await closeDrawer()
      await expect(page.getByText(signOutAlert)).toHaveCount(0)
      await openDrawer()
      await expect.soft(alert, `${label}: alert after reopening`).toHaveText([signOutAlert])
      await expect.soft(button, `${label}: retry enabled after reopening`).toBeEnabled()
      stopOnFailure()
    }
  }

  const accept = async (status: number) => {
    const label = `${name}, accepted ${status}`
    const before = await expectReady(label)
    const requests = await click(label)
    await expectHeld(label, requests)
    await answer(label, { status, body: '' })
    await expect.soft(page, `${label}: sign-in URL`).toHaveURL('/sign-in')
    await expect.soft(page.getByRole('form', { name: 'Password sign-in' }), `${label}: sign-in form`).toBeVisible()
    const after = await read()
    const { 'conveyor-workspace': _, ...unrelated } = before.local
    expect.soft(after.local['conveyor-workspace'], `${label}: remembered workspace removed`).toBeUndefined()
    expect.soft(unrelated['unrelated-choice'], label).toBe('kept')
    expect.soft(after.local, `${label}: only the remembered workspace removed`).toEqual(unrelated)
    expect.soft(after.session, `${label}: session storage kept`).toEqual(before.session)
    expect.soft(after.seed, `${label}: seeded entry cleared`).toBeUndefined()
    expect.soft(after.queries, `${label}: cache empty`).toEqual([])
    expect
      .soft(after.removed, `${label}: every entry removed`)
      .toEqual(expect.arrayContaining(before.queries.map(([hash]) => hash)))
    expect.soft(after.trace, `${label}: cleanup order`).toEqual(['remove conveyor-workspace', 'clear'])
    expect.soft([after.sameClient, after.document], `${label}: same page`).toEqual([true, first.document])
    await expectRequests(label, requests)
  }

  return {
    context,
    page,
    posts,
    button,
    alert,
    opener,
    heading,
    openDrawer,
    closeDrawer,
    read,
    click,
    expectHeld,
    expectRequests,
    answer,
    refuse,
    accept,
  }
}

// Soft checks name every broken rule of one step. The step after it would only
// fail for the same reason, so the test ends here.
function stopOnFailure() {
  expect(test.info().errors.map((error) => error.message)).toEqual([])
}

// case: req-invitations-and-sign-in AC-4.3
test('failed sign-out keeps workspace data until a successful retry', async ({ browser, baseURL }) => {
  test.setTimeout(120_000)
  const rows: Array<{ name: string; phone?: boolean; refusals: SignOutAnswer[]; accepted: number }> = [
    { name: 'store failure', refusals: [{ status: 500, body: 'private store detail' }], accepted: 204 },
    { name: 'network failure', phone: true, refusals: ['abort'], accepted: 204 },
    {
      name: 'two refusals',
      refusals: [{ status: 403, body: 'private refusal detail' }, 'unreadable'],
      accepted: 204,
    },
    { name: 'no session', refusals: [], accepted: 400 },
    { name: 'ended session', refusals: [], accepted: 401 },
  ]
  for (const row of rows) {
    await test.step(row.name, async () => {
      const tab = await openSignOutPage(browser, baseURL, row.name, { phone: row.phone })
      for (const refusal of row.refusals) await tab.refuse(refusal)
      await tab.accept(row.accepted)
      expect((await tab.read()).unreadable).toBe(row.refusals.includes('unreadable') ? 1 : 0)
      expect(tab.posts).toEqual(
        Array(row.refusals.length + 1).fill({ method: 'POST', proof: '1', authorization: undefined }),
      )
      await tab.context.close()
    })
  }

  await test.step('the lock and the alert outlive the sidebar that sent the request', async () => {
    const other = { id: 'other', name: 'Other' }
    const tab = await openSignOutPage(browser, baseURL, 'moved', { phone: true, workspaces: [demoWorkspace, other] })
    const { page, button, alert } = tab
    // Wherever it stands: on the page or beside the button.
    const warning = page.getByRole('alert').filter({ hasText: signOutAlert })

    // The browser reports no network, and the request is still sent and fails.
    await page.evaluate(() => window.dispatchEvent(new Event('offline')))
    const first = await tab.click('offline')
    await tab.closeDrawer()
    await tab.answer('offline', 'abort')
    await expect(page).toHaveURL('/w/demo/settings')
    await expect(warning, 'offline: one alert on the page').toHaveText([signOutAlert])
    await expect(warning).toBeVisible()
    await expect(alert).toHaveCount(0)
    await expect(tab.heading).toBeVisible()
    await expect(tab.opener).toBeFocused()
    await page.evaluate(() => window.dispatchEvent(new Event('online')))
    await tab.openDrawer()
    await expect(alert).toHaveText([signOutAlert])
    await expect(warning, 'offline: one alert after opening').toHaveCount(1)
    await tab.closeDrawer()
    await expect(warning, 'offline: hidden after it was seen').toHaveCount(0)
    await tab.openDrawer()
    await expect(alert).toHaveText([signOutAlert])
    await expect(button).toBeEnabled()
    await tab.expectRequests('offline', first)

    // Widening the page and choosing another workspace each mount a new sidebar.
    const second = await tab.click('moved')
    await page.setViewportSize({ width: 1280, height: 800 })
    await expect(tab.opener).toHaveCount(0)
    await tab.expectHeld('widened', second)
    await page.getByRole('button', { name: 'Switch to Other' }).click()
    await expect(page).toHaveURL('/w/other/')
    await tab.expectHeld('switched', second)
    const elsewhere = page.getByRole('button', { name: 'Switch to Demo' })
    await elsewhere.focus()
    await tab.answer('switched', { status: 500, body: 'private store detail' })
    await expect(alert).toHaveText([signOutAlert])
    await expect(button).toBeEnabled()
    await expect(elsewhere).toBeFocused()
    await elsewhere.click()
    await expect(page).toHaveURL('/w/demo/')
    await expect(alert).toHaveText([signOutAlert])
    await page.setViewportSize({ width: 375, height: 812 })
    await expect(tab.opener).toBeVisible()
    await expect(warning).toHaveCount(0)
    await tab.openDrawer()
    await expect(alert).toHaveText([signOutAlert])
    await tab.expectRequests('switched', second)

    const third = await tab.click('accepted')
    await tab.closeDrawer()
    await tab.answer('accepted', { status: 204, body: '' })
    await expect(page).toHaveURL('/sign-in')
    const after = await tab.read()
    expect(after.local['conveyor-workspace']).toBeUndefined()
    expect(after.queries).toEqual([])
    await tab.expectRequests('accepted', third)
    await tab.context.close()
  })
})
