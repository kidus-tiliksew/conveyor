// The archive of a workspace from its own page: what the section and the
// dialog show, what leaves the browser on success, and what stays on a refusal.
// A fake server answers in the shapes internal/httpapi/workspace_archive.go
// writes, and answers every read of a workspace outside its list as the real
// one does: 404 workspace_not_found. It proves the page, not the server.
import type { QueryClient } from '@tanstack/react-query'
import { type Browser, expect, type Locator, type Page, type Route, test } from '@playwright/test'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { callerIdentity } from './helpers/caller-identity'
import { controlWorkspaceChanges } from './helpers/workspace-changes'

type Workspace = { id: string; name: string }
type Call = { method: string; path: string; search: string; workspace: string; body: unknown }
type Answer = { status?: number; json?: unknown; body?: string; headers?: Record<string, string>; abort?: boolean }

interface Server {
  workspaces: Workspace[]
  role: string
  canCreate: boolean
  counts: unknown
  timeouts: Record<string, string>
  // Replaces the answer of one request, and can hold it. Undefined keeps the
  // fake server's own answer, which it works out after the hold.
  reply?: (call: Call) => Promise<Answer | undefined> | Answer | undefined
}

const alpha = { id: 'alpha', name: 'Café Ops' }
const beta = { id: 'beta', name: 'Beta Lab' }
const gamma = { id: 'gamma', name: 'Gamma Works' }
const description =
  'This workspace will disappear for everyone. All work in it will stop. Conveyor will delete nothing. You will lose unsaved edits.'
const changedText = 'The counts changed. Check the new counts.'
const countsText = 'Conveyor cannot show the counts. Try again.'
const nameText = 'Conveyor cannot load the workspace name. Try again.'
const renamedText = 'The workspace name changed. Type the new name.'
const unconfirmedText = 'Conveyor did not confirm the archive. Reload the page to check.'
const requestText = 'Conveyor cannot accept this request. Check the workspace name.'
const serverText = 'raw text of the server'

function gate() {
  let open = () => {}
  const opened = new Promise<void>((resolve) => {
    open = resolve
  })
  return { opened, open }
}

const notFound: Answer = {
  status: 404,
  headers: { 'X-Conveyor-Error-Code': 'workspace_not_found' },
  json: { error: 'workspace_not_found', message: serverText },
}

// No page may list or restore an archived workspace.
function isForbidden(path: string) {
  return path.startsWith('/v1/archived-workspaces') || /\/restore\/?$/.test(path)
}

function receipt(id: string) {
  return { id, archived: true, archived_at: '2026-12-24T10:00:00.123456Z', archived_by: 'usr_ada' }
}

async function answer(server: Server, call: Call): Promise<Answer> {
  const { method, path, workspace } = call
  const record = server.workspaces.find((item) => item.id === workspace)
  if (path === '/v1/workspaces') return { json: server.workspaces }
  if (workspace && !record) return notFound
  if (path === `/v1/workspaces/${workspace}/archive-preview`) return { json: server.counts }
  if (path === `/v1/workspaces/${workspace}/archive` && method === 'POST') {
    if ((call.body as { name?: unknown }).name !== record?.name)
      return {
        status: 400,
        headers: { 'X-Conveyor-Error-Code': 'workspace_name_mismatch' },
        json: { error: 'workspace_name_mismatch', message: serverText },
      }
    server.workspaces = server.workspaces.filter((item) => item.id !== workspace)
    return { json: receipt(workspace) }
  }
  if (path === '/v1/workspace') return { json: { workspace, max_bounces: 3, database: 'postgres', repos: [] } }
  if (path === '/v1/workspace/config') {
    if (method === 'PUT') {
      const { document } = call.body as { document: { work_order_queue_timeout: string } }
      server.timeouts[workspace] = document.work_order_queue_timeout
      return { json: { event_id: 7, version: 2, document } }
    }
    const document = {
      workspace,
      max_bounces: 3,
      work_order_queue_timeout: server.timeouts[workspace] ?? '24h',
      stage_timeouts: { spec: '30m', implement: '4h', review: '1h' },
      review: { seats: [{}] },
      execution: { default_plan_state: 'needed', merge_approval: true },
      repos: [],
      monitor: { enabled: false, repositories: [], poll_interval: '1m', startup_window: '24h' },
    }
    return { json: { document, version: 1 } }
  }
  if (path === '/v1/pending-proposals')
    return { json: { items: [], attention: { total: 0, task_count: 0, pending_proposal_count: 0 } } }
  if (path.endsWith('/verification-kits')) return { json: { repositories: [] } }
  if (path.endsWith('/verification-kits/proposals')) return { json: { items: [], total: 0, limit: 25, offset: 0 } }
  if (path.endsWith('/companions')) return { json: { companions: [] } }
  if (path.endsWith('/companions/agents')) return { json: { agents: [] } }
  if (path.startsWith('/v1/tasks/'))
    return { status: 404, json: { error: 'task_not_found', message: 'task not found' } }
  return { json: [] }
}

// Opens one page on the fake server. `calls` holds every request that the page
// sent, recorded before any answer, and a request that followed a redirect too.
async function openPage(browser: Browser, baseURL: string | undefined, options: Partial<Server> = {}) {
  const context = await browser.newContext({ baseURL, permissions: ['clipboard-read', 'clipboard-write'] })
  await context.addCookies([{ name: 'conveyor_session', value: 'synthetic', url: `${baseURL}/v1` }])
  const server: Server = {
    workspaces: [alpha],
    role: 'operator',
    canCreate: false,
    counts: { unfinished_tasks: 3, live_claims: 2 },
    timeouts: {},
    ...options,
  }
  const tab = async () => {
    const page = await context.newPage()
    const calls: Call[] = []
    const read = (route: Pick<Route, 'request'>): Call => {
      const request = route.request()
      const url = new URL(request.url())
      return {
        method: request.method(),
        path: url.pathname,
        search: url.search,
        workspace:
          url.searchParams.get('workspace_id') ??
          (url.pathname === '/v1/workspaces/new' ? '' : (/^\/v1\/workspaces\/([^/]+)\//.exec(url.pathname)?.[1] ?? '')),
        body: request.postData() ? request.postDataJSON() : undefined,
      }
    }
    page.on('request', (request) => {
      if (new URL(request.url()).pathname.startsWith('/v1/')) calls.push(read({ request: () => request }))
    })
    const changes = await controlWorkspaceChanges(page)
    await page.route('**/v1/**', async (route) => {
      const call = read(route)
      const own = await server.reply?.(call)
      if (own?.abort) return route.abort('failed')
      if (own) return route.fulfill(own)
      if (call.path === '/v1/me') {
        if (call.workspace && !server.workspaces.some((item) => item.id === call.workspace))
          return route.fulfill(notFound)
        const identity = { id: 'usr_ada', role: server.role, can_create_workspaces: server.canCreate }
        return route.fulfill({ json: callerIdentity(identity, route.request()) })
      }
      if (isBoardLanePath(call.path) && server.workspaces.some((item) => item.id === call.workspace))
        return fulfillBoardLanes(route)
      return route.fulfill(await answer(server, call))
    })
    const sent = (method: string, path: string, workspace?: string) =>
      calls.filter(
        (call) =>
          call.method === method && call.path === path && (workspace === undefined || call.workspace === workspace),
      ).length
    return {
      page,
      calls,
      changes,
      sent,
      lists: () => sent('GET', '/v1/workspaces'),
      previews: () => calls.filter((call) => call.path.endsWith('/archive-preview')).length,
      posts: () => calls.filter((call) => call.path.endsWith('/archive')),
      rail: page.getByRole('navigation', { name: 'Workspaces' }),
      opener: page.getByRole('button', { name: 'Archive workspace' }),
      draft: page.getByLabel('Work-order queue timeout'),
    }
  }
  return { context, server, tab, ...(await tab()) }
}

type Tab = Omit<Awaited<ReturnType<typeof openPage>>, 'context' | 'server' | 'tab'>

function dialogOf(page: Page, name = alpha.name) {
  const dialog = page.getByRole('dialog', { name: `Archive ${name}?` })
  return {
    dialog,
    input: dialog.getByRole('textbox'),
    confirm: dialog.getByRole('button', { name: 'Archive workspace' }),
    status: dialog.getByRole('status'),
    alert: dialog.getByRole('alert'),
    retry: dialog.getByRole('button', { name: 'Retry' }),
  }
}

// Opens the dialog and waits for the first counts.
async function openDialog(tab: Tab, name = alpha.name) {
  await tab.opener.click()
  const parts = dialogOf(tab.page, name)
  await expect(parts.status).toContainText('Unfinished tasks:')
  return parts
}

function lines(locator: Locator) {
  return locator.evaluate((element) =>
    (element as HTMLElement).innerText
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean),
  )
}

function railNames(rail: Locator) {
  return rail.locator('button, a').evaluateAll((items) => items.map((item) => item.getAttribute('aria-label')))
}

function storage(page: Page) {
  return page.evaluate(() => ({ local: { ...localStorage }, session: { ...sessionStorage } }))
}

type ClientWindow = { __conveyorQueryClient: QueryClient; __listLog: string[] }

// The cached keys that name a workspace.
function cachedKeys(page: Page, workspace: string) {
  return page.evaluate(
    (id) =>
      (window as unknown as ClientWindow).__conveyorQueryClient
        .getQueryCache()
        .getAll()
        .filter((query) => query.queryKey[1] === id)
        .map((query) => String(query.queryKey[0])),
    workspace,
  )
}

// Asks for the workspace list again, as a window focus does.
function refreshList(page: Page) {
  return page.evaluate(() => {
    void (window as unknown as ClientWindow).__conveyorQueryClient.refetchQueries({ queryKey: ['workspaces'] })
  })
}

// Reads every shown query of the workspace again.
function readAgain() {
  void (window as unknown as ClientWindow).__conveyorQueryClient.refetchQueries({
    type: 'active',
    predicate: (query) => query.queryKey[1] === 'alpha',
  })
}

// Follows an address as a link does, without loading the page again.
function openInApp(address: string) {
  const { __TSR_ROUTER__: router } = window as unknown as {
    __TSR_ROUTER__: { navigate: (to: { href: string }) => Promise<void> }
  }
  return router.navigate({ href: address })
}

// Lets the page's own timer repeat a read. The read's retry can move the next
// turn, so the clock runs until the read is really sent.
async function nextTurn(page: Page, reads: () => number) {
  const before = reads()
  for (let step = 0; step < 30 && reads() === before; step++) await page.clock.runFor(3_000)
  await expect.poll(reads).toBeGreaterThan(before)
}

async function expectNotFoundPage(page: Page, address: string) {
  await expect(page).toHaveURL(address)
  await expect
    .poll(() => lines(page.locator('main')))
    .toEqual(['Page not found', 'This address names nothing you can open. Choose a workspace from the left rail.'])
}

// case: req-workspace-archive REQ-2
test('Archive section and confirmation', async ({ browser, baseURL }) => {
  test.setTimeout(120_000)

  await test.step('only a person who manages the workspace sees the section', async () => {
    const rails: string[] = []
    for (const role of ['operator', 'maintainer']) {
      const { context, page, opener, rail, calls } = await openPage(browser, baseURL, { role, canCreate: true })
      await page.goto('/w/alpha/workspace')
      await expect.poll(() => calls.some((call) => call.path === '/v1/me' && call.workspace === 'alpha')).toBe(true)
      await expect(page.getByRole('link', { name: 'New workspace' })).toBeVisible()
      await expect(opener).toHaveCount(role === 'operator' ? 1 : 0)
      await expect(page.getByText('This action does not save your edits.')).toHaveCount(role === 'operator' ? 1 : 0)
      if (role === 'maintainer') {
        await expect(page.locator('main').getByRole('heading')).toHaveText([
          'Workspace',
          'Decision mode',
          'alpha',
          'Proposed checks',
          'Verification kits',
          'Environments',
          'Members',
        ])
        await expect(page.getByText('Archive workspace')).toHaveCount(0)
      }
      // The rail is the same for both, and holds no other control.
      expect(await railNames(rail)).toEqual(['Switch to Café Ops', 'Add workspace'])
      rails.push(await rail.evaluate((element) => element.outerHTML))
      await context.close()
    }
    expect(rails[1]).toBe(rails[0])
  })

  await test.step('a permission read that waits or fails shows no section', async () => {
    const held = gate()
    let fails = false
    const { context, page, opener, calls } = await openPage(browser, baseURL, {
      reply: async ({ path, workspace }) => {
        if (path !== '/v1/me' || workspace !== 'alpha') return undefined
        await held.opened
        return fails ? { status: 500, body: serverText } : undefined
      },
    })
    const identity = () =>
      page.evaluate(
        () =>
          (window as unknown as ClientWindow).__conveyorQueryClient.getQueryState(['caller-identity', 'alpha'])?.status,
      )
    await page.goto('/w/alpha/workspace')
    await expect(page.getByRole('heading', { name: 'Members' })).toBeVisible()
    expect(await identity()).toBe('pending')
    await expect(opener).toHaveCount(0)
    held.open()
    await expect(opener).toBeVisible()
    fails = true
    const { dialog } = await openDialog({ page, opener } as Tab)
    await page.evaluate(() =>
      (window as unknown as ClientWindow).__conveyorQueryClient.refetchQueries({
        queryKey: ['caller-identity', 'alpha'],
      }),
    )
    expect(await identity()).toBe('error')
    await expect(dialog).toHaveCount(0)
    await expect(opener).toHaveCount(0)
    expect(calls.filter((call) => call.method !== 'GET')).toEqual([])
    await context.close()
  })

  await test.step('the page of a person with no workspace says nothing about an archive', async () => {
    for (const canCreate of [true, false]) {
      const { context, page, calls } = await openPage(browser, baseURL, { workspaces: [], canCreate })
      await page.goto('/')
      await expect
        .poll(() => lines(page.locator('main')))
        .toEqual(
          canCreate
            ? ['Welcome to Conveyor', 'No workspaces yet. Create one to start the line.', 'Create workspace']
            : ['Welcome to Conveyor', 'Pick a workspace from the left rail to see its tasks.'],
        )
      expect(calls.some((call) => call.path === '/v1/workspaces')).toBe(true)
      expect(calls.filter((call) => isForbidden(call.path))).toEqual([])
      await context.close()
    }
  })

  await test.step('the dialog says what happens, and only the exact name confirms it', async () => {
    const tab = await openPage(browser, baseURL)
    const { context, page, opener, calls } = tab
    await page.goto('/w/alpha/workspace')
    await expect(opener).toBeVisible()
    // The matcher knows what it looks for, and the shell sent none of it.
    expect(
      ['/v1/archived-workspaces', '/v1/archived-workspaces/alpha/restore', '/v1/workspaces/alpha/restore'].map(
        isForbidden,
      ),
    ).toEqual([true, true, true])
    expect(isForbidden('/v1/workspaces/alpha/archive-preview')).toBe(false)
    expect(calls.length).toBeGreaterThan(0)
    expect(calls.filter((call) => isForbidden(call.path) || call.path.includes('archive'))).toEqual([])

    await opener.focus()
    await page.keyboard.press('Enter')
    const { dialog, input, confirm, status } = dialogOf(page)
    const command = `conveyor --server ${new URL(page.url()).origin} workspace restore alpha`
    await expect(status).toContainText('Live claims')
    expect(await lines(dialog)).toEqual([
      'Archive Café Ops?',
      description,
      'Unfinished tasks: 3',
      'Live claims (work agents hold now): 2',
      'To restore this workspace, run this command:',
      command,
      'Type the workspace name exactly: Café Ops',
      'Cancel',
      'Archive workspace',
    ])

    const code = dialog.locator('code')
    await code.selectText()
    expect(await page.evaluate(() => getSelection()?.toString())).toBe(command)
    await dialog.getByRole('button', { name: 'Copy restore command' }).click()
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(command)

    // Tab stays inside: the last control leads to the first, and back.
    await input.fill(alpha.name)
    await confirm.focus()
    await page.keyboard.press('Tab')
    await expect(dialog.getByRole('button', { name: /Cop/ })).toBeFocused()
    await page.keyboard.press('Shift+Tab')
    await expect(confirm).toBeFocused()

    for (const wrong of ['', 'café ops', ' Café Ops', 'Café Ops ', 'Café  Ops', 'Cafe\u0301 Ops', 'alpha']) {
      await input.fill(wrong)
      await expect(confirm, JSON.stringify(wrong)).toBeDisabled()
      await input.press('Enter')
    }

    // Each way out returns the focus to the opener, and the name is gone.
    for (const leave of [
      () => page.keyboard.press('Escape'),
      () => dialog.getByRole('button', { name: 'Cancel' }).click(),
      () => page.mouse.click(5, 5),
    ]) {
      await expect(dialog).toBeVisible()
      await leave()
      await expect(dialog).toHaveCount(0)
      await expect(opener).toBeFocused()
      await page.keyboard.press('Enter')
      await expect(input).toHaveValue('')
      await expect(status).toContainText('Live claims')
    }
    const previews = tab.previews()
    expect(previews).toBe(4)
    expect(tab.posts()).toEqual([])

    // The same Enter that did nothing for a wrong name archives with the exact
    // one, so the attempts above really reached the form.
    await input.fill(alpha.name)
    await expect(confirm).toBeEnabled()
    await input.press('Enter')
    await expect(page.getByRole('heading', { name: 'Welcome to Conveyor' })).toBeVisible()
    expect(tab.previews()).toBe(previews + 1)
    expect(tab.posts().map((call) => call.body)).toEqual([{ name: alpha.name }])
    await context.close()
  })

  await test.step('a name with a line break can be typed too', async () => {
    const name = 'Two\nLines'
    const tab = await openPage(browser, baseURL, { workspaces: [{ id: 'alpha', name }] })
    const { context, page, opener } = tab
    await page.goto('/w/alpha/workspace')
    await opener.click()
    const dialog = page.getByRole('dialog')
    const input = dialog.getByRole('textbox')
    const confirm = dialog.getByRole('button', { name: 'Archive workspace' })
    await expect(dialog.getByRole('status')).toContainText('Live claims')
    await input.fill('Two Lines')
    await expect(confirm).toBeDisabled()
    await input.fill(name)
    await confirm.click()
    await expect(page).toHaveURL('/')
    expect(tab.posts().map((call) => call.body)).toEqual([{ name }])
    await context.close()
  })

  await test.step('an edit or a rename ends a confirmation that still waits', async () => {
    let held = gate()
    held.open()
    const tab = await openPage(browser, baseURL, {
      reply: async ({ path }) => {
        if (path.endsWith('/archive-preview')) await held.opened
        return undefined
      },
    })
    const { context, server, page } = tab
    await page.goto('/w/alpha/workspace')
    const { dialog, input, confirm, status } = await openDialog(tab)
    const rename = async (name: string) => {
      server.workspaces = [{ id: 'alpha', name }]
      await refreshList(page)
      await expect(page.getByRole('dialog').getByText(`Type the workspace name exactly: ${name}`)).toBeVisible()
    }
    const put = (text: string) =>
      input.evaluate((field: HTMLInputElement, value) => {
        field.value = value
      }, text)
    // What happens while the last count check is held, and what the field holds
    // afterwards.
    const changes: Array<[string, () => Promise<unknown>, string]> = [
      ['another name', () => input.fill('WRONG'), 'WRONG'],
      ['an empty field', () => input.fill(''), ''],
      [
        'an edit and back',
        async () => {
          await input.fill('WRONG')
          await input.fill(alpha.name)
        },
        alpha.name,
      ],
      [
        'a rename and back',
        async () => {
          await rename('Café Ops Two')
          await rename(alpha.name)
          await expect(input).toHaveValue('')
          await input.fill(alpha.name)
        },
        alpha.name,
      ],
      // The next two put a text into the field before the page hears of it.
      ['a text that is ahead of the page', () => put('WRONG'), alpha.name],
      [
        'a rename and back, with the old text put back',
        async () => {
          await rename('Café Ops Two')
          await rename(alpha.name)
          await expect(input).toHaveValue('')
          await put(alpha.name)
        },
        '',
      ],
    ]
    const press = { button: () => confirm.click(), Enter: () => input.press('Enter') }
    for (const way of ['button', 'Enter'] as const) {
      for (const [what, change, after] of changes) {
        await test.step(`${what}, by ${way}`, async () => {
          await input.fill(alpha.name)
          await expect(confirm).toBeEnabled()
          const previews = tab.previews()
          held = gate()
          await press[way]()
          await expect.poll(tab.previews).toBe(previews + 1)
          await expect(status).toContainText('Checking the counts…')
          await change()
          held.open()
          // A write would close the dialog, so this waits for either end.
          await expect(page.getByText('Checking the counts…')).toHaveCount(0)
          expect(tab.posts()).toEqual([])
          await expect(dialog).toBeVisible()
          await expect(input).toHaveValue(after)
          expect(tab.previews()).toBe(previews + 1)
        })
      }
    }
    // The same press with nothing changed sends one write.
    await input.fill(alpha.name)
    await expect(confirm).toBeEnabled()
    const previews = tab.previews()
    held = gate()
    await input.press('Enter')
    await expect.poll(tab.previews).toBe(previews + 1)
    held.open()
    await expect(page).toHaveURL('/')
    expect(tab.posts().map((call) => call.body)).toEqual([{ name: alpha.name }])
    await context.close()
  })

  await test.step('the last look before the write sees what the page does not show yet', async () => {
    // Each change lands with the answer of the last count check, before the page
    // can render it. `none` shows that the same path writes.
    const changes = {
      none: () => {},
      name: (client: QueryClient) => client.setQueryData(['workspaces'], [{ id: 'alpha', name: 'Café Ops Two' }]),
      permission: (client: QueryClient) =>
        client.setQueryData(['caller-identity', 'alpha'], (identity: object | undefined) => ({
          ...identity,
          capabilities: ['view_workspace'],
        })),
      // The router knows the new address, and the page still shows the old one.
      address: () => {
        const { history } = (window as unknown as { __TSR_ROUTER__: { history: { location: object } } }).__TSR_ROUTER__
        const { location } = history
        Object.defineProperty(history, 'location', { get: () => ({ ...location, pathname: '/w/beta/' }) })
      },
    }
    for (const [what, change] of Object.entries(changes)) {
      await test.step(what, async () => {
        const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
        const { context, page } = tab
        await page.goto('/w/alpha/workspace')
        const { dialog, input, confirm } = await openDialog(tab)
        await input.fill(alpha.name)
        await page.evaluate((source) => {
          const act = (0, eval)(`(${source})`) as (client: QueryClient) => void
          const json = Response.prototype.json
          Response.prototype.json = async function () {
            const body: unknown = await json.call(this)
            if (this.url.endsWith('/archive-preview')) act((window as unknown as ClientWindow).__conveyorQueryClient)
            return body
          }
        }, change.toString())
        await confirm.click()
        if (what === 'none') await expect(page).toHaveURL('/w/beta/')
        if (what === 'name') await expect(page.getByRole('dialog').getByRole('status')).toContainText(renamedText)
        else if (what === 'address') await expect(confirm).toBeEnabled()
        else await expect(dialog).toHaveCount(0)
        expect(tab.previews()).toBe(2)
        expect(tab.posts()).toHaveLength(what === 'none' ? 1 : 0)
        await context.close()
      })
    }
  })
})

// case: req-workspace-archive REQ-1
test('Archive and leave the workspace', async ({ browser, baseURL }) => {
  test.setTimeout(180_000)

  await test.step('one archive, after the counts were read again', async () => {
    const preview = gate()
    const again = gate()
    const post = gate()
    const save = gate()
    const lateList = gate()
    const lateRead = gate()
    let step: 'open' | 'changed' | 'confirm' = 'open'
    let late = false
    const tab = await openPage(browser, baseURL, {
      workspaces: [beta, alpha, gamma],
      reply: async ({ method, path, workspace }) => {
        if (path.endsWith('/archive-preview') && step === 'changed') await preview.opened
        if (path.endsWith('/archive-preview') && step === 'confirm') await again.opened
        if (path.endsWith('/archive')) await post.opened
        if (method === 'PUT') await save.opened
        if (late && path === '/v1/workspaces') {
          await lateList.opened
          return { json: [beta, alpha, gamma] }
        }
        if (late && path === '/v1/workspace' && workspace === 'alpha') {
          await lateRead.opened
          return { json: { workspace, max_bounces: 3, database: 'late', repos: [] } }
        }
        return undefined
      },
    })
    const { context, server, page, changes, draft, sent, rail } = tab
    await page.goto('/w/alpha/workspace')
    const saves = () => sent('PUT', '/v1/workspace/config')
    // A save of its own is a write that the page sends, so its absence later
    // means something.
    await draft.fill('36h')
    await expect(tab.opener).toBeEnabled()
    await page.getByRole('button', { name: 'Save changes' }).click()
    await expect(tab.opener).toBeDisabled()
    save.open()
    await expect(page.getByText(/Recorded config.updated event 7/)).toBeVisible()
    expect(saves()).toBe(1)
    await draft.fill('37h')
    await expect(page.getByText('Unsaved changes', { exact: true })).toBeVisible()
    await changes.ready()

    const { dialog, input, confirm, status } = await openDialog(tab)
    expect(saves()).toBe(1)
    expect(tab.previews()).toBe(1)
    await input.fill(alpha.name)

    // The counts moved since the dialog opened: no write leaves before the
    // person saw the new ones.
    step = 'changed'
    server.counts = { unfinished_tasks: 4, live_claims: 0 }
    await confirm.click()
    await expect.poll(tab.previews).toBe(2)
    await expect(status).toContainText('Checking the counts…')
    expect(tab.posts()).toEqual([])
    preview.open()
    await expect(status).toContainText(changedText)
    expect(await lines(status)).toEqual(['Unfinished tasks: 4', 'Live claims (work agents hold now): 0', changedText])
    expect(tab.posts()).toEqual([])
    await expect(input).toHaveValue(alpha.name)

    // Two presses in one turn start one check and one write.
    step = 'confirm'
    await dialog.locator('form').evaluate((form: HTMLFormElement) => {
      form.requestSubmit()
      form.requestSubmit()
    })
    await expect.poll(tab.previews).toBeGreaterThan(2)
    again.open()
    await expect.poll(() => tab.posts().length).toBeGreaterThan(0)
    expect(tab.previews()).toBe(3)
    await expect(dialog.getByRole('button', { name: 'Archiving…' })).toBeDisabled()
    await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeDisabled()
    await page.keyboard.press('Escape')
    await expect(dialog).toBeVisible()

    // Reads that started before the archive are still open when it succeeds.
    late = true
    const reads = sent('GET', '/v1/workspace', 'alpha')
    const listReads = tab.lists()
    await page.evaluate(() => {
      const target = window as unknown as ClientWindow
      const client = target.__conveyorQueryClient
      client.setQueryData(['sentinel', 'alpha'], 'old')
      client.setQueryData(['sentinel', 'gamma'], { kept: true })
      client.setQueryData(['sentinel'], { kept: true })
      localStorage.setItem('sentinel', 'kept')
      void client.refetchQueries({ queryKey: ['workspaces'] })
      void client.refetchQueries({ queryKey: ['workspace', 'alpha'] })
      target.__listLog = []
      client.getQueryCache().subscribe((event) => {
        if (event.type !== 'updated' || event.query.queryKey[0] !== 'workspaces') return
        const ids = (event.query.state.data as Array<{ id: string }>).map((item) => item.id)
        target.__listLog.push(`${event.query.state.fetchStatus} ${ids.join(' ')}`)
      })
    })
    await expect.poll(() => sent('GET', '/v1/workspace', 'alpha')).toBe(reads + 1)
    await expect.poll(tab.lists).toBe(listReads + 1)
    const entries = await page.evaluate(() => history.length)
    const lists = tab.lists()
    post.open()

    // The first remaining workspace opens in the place of the old address.
    await expect(page).toHaveURL('/w/beta/')
    await expect(page.getByRole('link', { name: 'Tasks', exact: true })).toHaveAttribute('aria-current', 'page')
    expect(await page.evaluate(() => history.length)).toBe(entries)
    await expect(page.locator('main')).toBeFocused()
    expect(await railNames(rail)).toEqual(['Switch to Beta Lab', 'Switch to Gamma Works'])
    // The older list read stopped first, and only then did the list change.
    expect(await page.evaluate(() => (window as unknown as ClientWindow).__listLog.slice(0, 2))).toEqual([
      'idle beta alpha gamma',
      'idle beta gamma',
    ])
    expect(await changes.connections()).toContainEqual({ url: '/v1/workspaces/alpha/changes', closed: true })
    expect((await changes.connections()).filter((connection) => !connection.closed)).toEqual([
      { url: '/v1/workspaces/beta/changes', closed: false },
    ])

    // The late answers arrive and bring nothing back.
    const answers = [
      page.waitForResponse((response) => new URL(response.url()).pathname === '/v1/workspaces'),
      page.waitForResponse((response) => response.url().includes('/v1/workspace?workspace_id=alpha')),
    ]
    lateList.open()
    lateRead.open()
    for (const response of await Promise.all(answers)) await response.finished()
    expect(await cachedKeys(page, 'alpha')).toEqual([])
    expect(await railNames(rail)).toEqual(['Switch to Beta Lab', 'Switch to Gamma Works'])
    expect(
      await page.evaluate(() => {
        const client = (window as unknown as ClientWindow).__conveyorQueryClient
        return [client.getQueryData(['sentinel', 'gamma']), client.getQueryData(['sentinel'])]
      }),
    ).toEqual([{ kept: true }, { kept: true }])
    expect(tab.lists()).toBe(lists)

    expect(tab.previews()).toBe(3)
    expect(saves()).toBe(1)
    expect(tab.posts()).toEqual([
      {
        method: 'POST',
        path: '/v1/workspaces/alpha/archive',
        search: '',
        workspace: 'alpha',
        body: { name: alpha.name },
      },
    ])
    expect(tab.calls.filter((call) => isForbidden(call.path))).toEqual([])
    const kept = await storage(page)
    expect(kept.local['conveyor-workspace']).toBe('beta')
    expect(kept.local.sentinel).toBe('kept')
    expect(JSON.stringify(kept)).not.toContain('37h')

    // The same workspace later shows what the server holds, not the old draft.
    late = false
    server.workspaces = [beta, alpha, gamma]
    await page.goto('/w/alpha/workspace')
    await expect(draft).toHaveValue('36h')
    await expect(page.getByText('Unsaved changes', { exact: true })).toHaveCount(0)
    await context.close()
  })

  await test.step('the write carries the session and the proof header, and nothing else names the workspace', async () => {
    const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
    const { context, page } = tab
    await page.goto('/w/alpha/workspace')
    const { input, confirm } = await openDialog(tab)
    await input.fill(alpha.name)
    const sending = page.waitForRequest((request) => request.method() === 'POST')
    await confirm.click()
    const headers = await (await sending).allHeaders()
    expect(headers['x-conveyor-csrf']).toBe('1')
    expect(headers['content-type']).toBe('application/json')
    expect(headers.cookie).toContain('conveyor_session=synthetic')
    expect(Object.keys(headers)).not.toContain('authorization')
    expect(Object.keys(headers)).not.toContain('x-workspace-id')
    await expect(page).toHaveURL('/w/beta/')
    await context.close()
  })

  await test.step('the last workspace leaves the page for a person with none', async () => {
    for (const [stored, after] of [
      ['alpha', undefined],
      ['gamma', 'gamma'],
    ]) {
      const tab = await openPage(browser, baseURL)
      const { context, page } = tab
      await page.goto('/w/alpha/workspace')
      const { input, confirm } = await openDialog(tab)
      expect((await storage(page)).local['conveyor-workspace']).toBe('alpha')
      // Another tab can have stored another workspace since.
      await page.evaluate((id) => localStorage.setItem('conveyor-workspace', id as string), stored)
      await input.fill(alpha.name)
      await confirm.click()
      await expect(page).toHaveURL('/')
      await expect
        .poll(() => lines(page.locator('main')))
        .toEqual(['Welcome to Conveyor', 'Pick a workspace from the left rail to see its tasks.'])
      await expect(page.locator('main')).toBeFocused()
      await expect(page.locator('body')).not.toContainText(/archive/i)
      expect((await storage(page)).local['conveyor-workspace']).toBe(after)
      expect(await tab.changes.open()).toBe(0)
      await context.close()
    }
  })

  await test.step('a person who moved on, or signed in again, stays where they are', async () => {
    const post = gate()
    const tab = await openPage(browser, baseURL, {
      workspaces: [gamma, alpha, beta],
      reply: async ({ path }) => {
        if (path.endsWith('/archive')) await post.opened
        return undefined
      },
    })
    const { context, page, rail } = tab
    await page.goto('/w/beta/')
    await page.getByRole('button', { name: 'Switch to Café Ops' }).click()
    await expect(page).toHaveURL('/w/alpha/')
    await page.getByRole('link', { name: 'Workspace', exact: true }).click()
    const { dialog, input, confirm } = await openDialog(tab)
    await input.fill(alpha.name)
    await confirm.click()
    await expect.poll(() => tab.posts().length).toBe(1)
    await page.evaluate(() => history.go(-2))
    await expect(page).toHaveURL('/w/beta/')
    await expect(dialog).toHaveCount(0)
    post.open()
    await expect.poll(() => railNames(rail)).toEqual(['Switch to Gamma Works', 'Switch to Beta Lab'])
    await expect(page).toHaveURL('/w/beta/')
    await context.close()

    const answered = gate()
    const signedIn = await openPage(browser, baseURL, {
      workspaces: [gamma, alpha],
      reply: async ({ path }) => {
        if (!path.endsWith('/archive')) return undefined
        await answered.opened
        return { json: receipt('alpha') }
      },
    })
    await signedIn.page.goto('/w/alpha/workspace')
    const next = await openDialog(signedIn)
    await next.input.fill(alpha.name)
    await next.confirm.click()
    await expect.poll(() => signedIn.posts().length).toBe(1)
    // A new sign-in empties the cache, and the new person's list has both.
    const lists = signedIn.lists()
    await signedIn.page.evaluate(async () => {
      const client = (window as unknown as ClientWindow).__conveyorQueryClient
      client.clear()
      // A later refresh reaches only an entry that has loaded once.
      await client.fetchQuery({
        queryKey: ['workspaces'],
        queryFn: () => fetch('/v1/workspaces').then((r) => r.json()),
      })
    })
    await expect.poll(signedIn.lists).toBeGreaterThan(lists)
    const answer = signedIn.page.waitForResponse((response) => response.url().endsWith('/archive'))
    answered.open()
    await (await answer).finished()
    await refreshList(signedIn.page)
    await expect.poll(signedIn.lists).toBeGreaterThan(lists + 1)
    await expect(signedIn.page).toHaveURL('/w/alpha/workspace')
    expect(
      await signedIn.page.evaluate(() =>
        (window as unknown as ClientWindow).__conveyorQueryClient
          .getQueryData<Array<{ id: string }>>(['workspaces'])
          ?.map((item) => item.id),
      ),
    ).toEqual(['gamma', 'alpha'])
    await signedIn.context.close()
  })

  await test.step('a notice that overtakes the receipt still ends on the next Board', async () => {
    const post = gate()
    const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
    const { context, server, page, changes } = tab
    server.reply = async ({ path }) => {
      if (!path.endsWith('/archive')) return undefined
      // The archive is done, and only its answer is late.
      server.workspaces = [beta]
      await post.opened
      return { json: receipt('alpha') }
    }
    await page.goto('/w/alpha/workspace')
    const { dialog, input, confirm } = await openDialog(tab)
    await input.fill(alpha.name)
    await confirm.click()
    await expect.poll(() => tab.posts().length).toBe(1)
    await changes.activity()
    await expectNotFoundPage(page, '/w/alpha/workspace')
    await expect(dialog).toHaveCount(0)
    post.open()
    await expect(page).toHaveURL('/w/beta/')
    await expect(page.locator('main')).toBeFocused()
    expect(tab.posts()).toHaveLength(1)
    await context.close()
  })

  await test.step('another tab asks the live list before it lets the workspace go', async () => {
    const first = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
    const { context, server } = first
    await first.page.goto('/w/alpha/workspace')
    await expect(first.opener).toBeVisible()
    const other = await first.tab()
    const { page, changes, sent, lists } = other
    await page.clock.install()
    const scoped = () => sent('GET', '/v1/workspace', 'alpha') + sent('GET', '/v1/pending-proposals', 'alpha')
    await page.goto('/w/alpha/tasks/gone')
    await expect(page.getByText('Task not found')).toBeVisible()
    const listed = lists()
    expect(listed).toBeGreaterThan(0)

    // A missing task, a dropped stream and a failed read name no lost
    // workspace. The stream comes back, and the list is not read.
    await changes.ready()
    await page.clock.runFor(300)
    await expect.poll(scoped).toBe(4)
    await changes.error()
    await page.clock.runFor(1_100)
    expect(await changes.open()).toBe(1)
    server.reply = ({ path, workspace }) =>
      path === '/v1/workspace' && workspace === 'alpha' ? { status: 500, body: serverText } : undefined
    await changes.ready()
    await page.clock.runFor(300)
    await expect.poll(scoped).toBe(6)
    await page.clock.runFor(5_000)
    await expect.poll(scoped).toBe(7)
    expect(lists()).toBe(listed)

    // Both reads say that the workspace is gone, but the list still has it.
    // They share one list read, neither is repeated, and the page stays.
    const answers = gate()
    const list = gate()
    server.reply = async ({ path, workspace }) => {
      if (workspace === 'alpha' && (path === '/v1/workspace' || path === '/v1/pending-proposals')) {
        await answers.opened
        return notFound
      }
      if (path === '/v1/workspaces') await list.opened
      return undefined
    }
    await changes.activity()
    await page.clock.runFor(300)
    await expect.poll(scoped).toBe(9)
    answers.open()
    const failed = () =>
      page.evaluate(() =>
        ['workspace', 'pending-proposals'].map(
          (family) =>
            (window as unknown as ClientWindow).__conveyorQueryClient.getQueryState([family, 'alpha'])?.status,
        ),
      )
    await expect.poll(failed).toEqual(['error', 'error'])
    await expect.poll(lists).toBe(listed + 1)
    list.open()
    await expect
      .poll(() =>
        page.evaluate(
          () => (window as unknown as ClientWindow).__conveyorQueryClient.getQueryState(['workspaces'])?.fetchStatus,
        ),
      )
      .toBe('idle')
    await page.clock.runFor(35_000)
    await expect(page.getByText('Task not found')).toBeVisible()
    expect(lists()).toBe(listed + 1)
    expect(scoped()).toBe(9)

    // A list that cannot be read proves nothing either. It gets its two usual
    // repeats and then rests.
    server.reply = ({ path, workspace }) => {
      if (path === '/v1/workspaces') return { status: 500, body: serverText }
      return workspace === 'alpha' && path !== `/v1/workspaces/alpha/changes` ? notFound : undefined
    }
    await changes.activity()
    await page.clock.runFor(300)
    await expect.poll(lists).toBe(listed + 2)
    for (const repeat of [3, 4]) {
      await page.clock.runFor(2_100)
      await expect.poll(lists).toBe(listed + repeat)
    }
    await page.clock.runFor(35_000)
    await expect(page.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
    expect(lists()).toBe(listed + 4)
    expect(scoped()).toBe(11)

    // The first tab archives it. The next notice ends the page of the other
    // tab at its own address, and nothing asks again.
    server.reply = undefined
    const { input, confirm } = await openDialog(first)
    await input.fill(alpha.name)
    await confirm.click()
    await expect(first.page).toHaveURL('/w/beta/')
    await expect(page.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
    await changes.activity()
    await page.clock.runFor(300)
    await expectNotFoundPage(page, '/w/alpha/tasks/gone')
    expect(lists()).toBe(listed + 5)
    expect(await changes.open()).toBe(0)
    expect(await cachedKeys(page, 'alpha')).toEqual([])
    const total = other.calls.length
    const connections = (await changes.connections()).length
    await page.clock.runFor(35_000)
    expect(other.calls).toHaveLength(total)
    expect(await changes.connections()).toHaveLength(connections)
    expect((await storage(page)).local['conveyor-workspace']).toBe('beta')
    expect(first.posts()).toHaveLength(1)
    await context.close()
  })

  await test.step('a page that refreshes by itself notices without a stream, and starts no loop', async () => {
    const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
    const { context, server, page, lists } = tab
    await page.clock.install()
    await page.goto('/w/alpha/monitor')
    await expect(page.getByRole('heading', { name: 'Repository monitor' })).toBeVisible()
    const monitor = () => tab.sent('GET', '/v1/monitor', 'alpha')
    const state = () =>
      page.evaluate(
        () => (window as unknown as ClientWindow).__conveyorQueryClient.getQueryState(['monitor', 'alpha'])?.status,
      )
    // One turn of the page's own 15-second refresh.
    const turn = () => nextTurn(page, monitor)
    await expect.poll(state).toBe('success')
    expect(lists()).toBe(1)

    // Only Monitor says that the workspace is gone. The list still has it, so
    // the page stays, and its next turns ask the list nothing.
    server.reply = ({ path }) => (path === '/v1/monitor' ? notFound : undefined)
    await turn()
    await expect.poll(lists).toBe(2)
    for (let count = 0; count < 3; count++) await turn()
    await expect.poll(state).toBe('error')
    await expect(page.getByRole('heading', { name: 'Repository monitor' })).toBeVisible()
    expect(lists()).toBe(2)

    // Once Monitor answers again, a new refusal asks again. The list cannot be
    // read: it gets its two usual repeats, and then the turns ask nothing.
    server.reply = undefined
    await turn()
    await expect.poll(state).toBe('success')
    server.reply = ({ path }) => {
      if (path === '/v1/workspaces') return { status: 500, body: serverText }
      return path === '/v1/monitor' ? notFound : undefined
    }
    await turn()
    for (const count of [3, 4, 5]) {
      await expect.poll(lists).toBe(count)
      await page.clock.runFor(2_100)
    }
    for (let count = 0; count < 3; count++) await turn()
    await expect(page.getByRole('heading', { name: 'Repository monitor' })).toBeVisible()
    expect(lists()).toBe(5)

    // Now it is really archived. No notice arrives, and Monitor alone finds out.
    server.reply = undefined
    await turn()
    await expect.poll(state).toBe('success')
    server.workspaces = [beta]
    await turn()
    await expectNotFoundPage(page, '/w/alpha/monitor')
    expect(lists()).toBe(6)
    expect(await tab.changes.open()).toBe(0)
    expect(await cachedKeys(page, 'alpha')).toEqual([])
    const total = tab.calls.length
    await page.clock.runFor(35_000)
    expect(tab.calls).toHaveLength(total)
    await context.close()
  })

  await test.step('a person can always ask again, and nothing else does', async () => {
    // The stream never opens, no window gets the focus, and no read of the
    // workspace succeeds between a failure and the recovery after it.
    const open = async (address: string, options: Partial<Server> = {}) => {
      const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta], ...options })
      await tab.page.clock.install()
      await tab.page.goto(address)
      await expect(tab.rail.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
      await tab.page.waitForLoadState('networkidle')
      const stays = () => expect(tab.rail.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
      // One list read that fails: its first request and its two usual repeats.
      const listFails = async (before: number) => {
        for (const count of [1, 2, 3]) {
          await expect.poll(tab.lists).toBeGreaterThanOrEqual(before + count)
          await tab.page.clock.runFor(2_100)
        }
        await tab.page.clock.runFor(5_000)
        expect(tab.lists()).toBe(before + 3)
      }
      return { ...tab, stays, listFails }
    }
    const listFailure: Answer = { status: 500, body: serverText }
    const row = {
      id: 'env-staging',
      name: 'staging',
      tracked_branches: {},
      github_environments: [],
      version_rule: null,
      timing_window_minutes: 60,
      archived: false,
      preview_url: '',
      auto_fix_enabled: false,
      created_by: 'usr_ada',
      created_at: '2026-12-01T09:00:00Z',
      keys: [],
      listening: false,
      last_signal_at: null,
      newest_unresolved: null,
    }

    const cases: Record<string, () => Promise<void>> = {
      'a timed read asks first, and the person repeats another one after the list works': async () => {
        let answer: Answer | undefined
        const tab = await open('/w/alpha/workspace', {
          role: 'contributor',
          reply: ({ path }) => {
            if (path === '/v1/workspaces') return answer
            return path === '/v1/environments' && !answer ? { json: [row] } : undefined
          },
        })
        const { page, server, lists, sent } = tab
        const refresh = page.getByRole('button', { name: 'Refresh verification kits' })
        const kits = () => sent('GET', '/v1/workspaces/alpha/verification-kits')
        const turn = () => nextTurn(page, () => sent('GET', '/v1/environments'))
        await expect(page.getByText('staging', { exact: true })).toBeVisible()
        expect(lists()).toBe(1)
        server.workspaces = [beta]
        answer = listFailure
        await turn()
        await tab.listFails(1)
        await turn()
        await turn()
        expect(lists()).toBe(4)

        // The press reads the list once more. The repeat of the kits read asks
        // nothing, and neither does the timer once the person has gone.
        const before = kits()
        await refresh.click()
        await tab.listFails(4)
        await expect.poll(kits).toBe(before + 2)
        await turn()
        await turn()
        expect(lists()).toBe(7)

        // The list works again. Only the person finds out.
        answer = { json: [beta] }
        await turn()
        await turn()
        expect(lists()).toBe(7)
        await tab.stays()
        await refresh.click()
        await expectNotFoundPage(page, '/w/alpha/workspace')
        expect(lists()).toBe(8)
        await tab.context.close()
      },
      'the list still had the workspace, which is archived afterwards': async () => {
        const kitsPath = '/v1/workspaces/alpha/verification-kits'
        const tab = await open('/w/alpha/workspace', { role: 'contributor' })
        const { page, server, lists, sent } = tab
        const refresh = page.getByRole('button', { name: 'Refresh verification kits' })
        server.reply = ({ path }) => (path === kitsPath ? notFound : undefined)
        const before = sent('GET', kitsPath)
        await refresh.click()
        await expect.poll(lists).toBe(2)
        await page.clock.runFor(1_100)
        await expect.poll(() => sent('GET', kitsPath)).toBe(before + 2)
        await expect(refresh).toBeEnabled()
        expect(lists()).toBe(2)
        await tab.stays()
        server.workspaces = [beta]
        await refresh.click()
        await expectNotFoundPage(page, '/w/alpha/workspace')
        expect(lists()).toBe(3)
        await tab.context.close()
      },
      'a companion read': async () => {
        let answer: Answer = listFailure
        const tab = await open('/w/alpha/workspace')
        const { page, server, lists, sent } = tab
        const companions = () => sent('GET', '/v1/workspaces/alpha/companions')
        const refresh = page.getByRole('button', { name: 'Refresh companion connections' })
        // Only the Companions reads are refused. The permission read never
        // answers, so the page keeps the permission, and every other read fails.
        server.reply = async ({ path, workspace }) => {
          if (path === '/v1/workspaces') return answer
          if (path === '/v1/me' && workspace) await gate().opened
          if (path.startsWith('/v1/workspaces/alpha/companions')) return notFound
          return workspace === 'alpha' ? { status: 500, body: serverText } : undefined
        }
        await refresh.click()
        await tab.listFails(1)
        await expect(refresh).toHaveCount(0)
        answer = { json: [beta] }
        await page.getByRole('link', { name: 'Monitor', exact: true }).click()
        await expect(page.getByRole('heading', { name: 'Repository monitor' })).toBeVisible()
        expect(lists()).toBe(4)
        const before = companions()
        await page.getByRole('link', { name: 'Workspace', exact: true }).click()
        await expect.poll(companions).toBeGreaterThan(before)
        await expectNotFoundPage(page, '/w/alpha/workspace')
        expect(lists()).toBe(5)
        await tab.context.close()
      },
      'Retry in the archive dialog, by mouse and by keyboard': async () => {
        let answer: Answer = listFailure
        const tab = await open('/w/alpha/workspace')
        const { page, server, lists } = tab
        const { dialog, alert, retry } = dialogOf(page)
        server.workspaces = [beta]
        server.reply = ({ path }) => (path === '/v1/workspaces' ? answer : undefined)
        await tab.opener.click()
        await expect(alert).toContainText(countsText)
        await tab.listFails(1)
        await retry.click()
        await tab.listFails(4)
        await expect(alert).toContainText(countsText)
        expect(tab.previews()).toBe(2)
        answer = { json: [beta] }
        await retry.focus()
        await page.keyboard.press('Enter')
        await expectNotFoundPage(page, '/w/alpha/workspace')
        await expect(dialog).toHaveCount(0)
        expect(tab.previews()).toBe(3)
        expect(lists()).toBe(8)
        expect(tab.posts()).toEqual([])
        await tab.context.close()
      },
    }
    for (const [what, first] of [
      ['cannot be read', listFailure],
      ['still holds the workspace', { json: [alpha, beta] }],
    ] as const) {
      cases[`Monitor's timer, while the list ${what}`] = async () => {
        let answer: Answer = first
        const tab = await open('/w/alpha/monitor')
        const { page, server, lists, sent } = tab
        const monitor = () => sent('GET', '/v1/monitor')
        const turn = () => nextTurn(page, monitor)
        server.reply = ({ path }) => {
          if (path === '/v1/workspaces') return answer
          return path === '/v1/monitor' ? notFound : undefined
        }
        await turn()
        if (first === listFailure) await tab.listFails(1)
        const asked = first === listFailure ? 4 : 2
        await expect.poll(lists).toBe(asked)
        for (let count = 0; count < 3; count++) await turn()
        expect(lists()).toBe(asked)
        // Archived, with a list that works: nobody acts, so the timer asks
        // nothing. After any press its next turn asks once.
        answer = { json: [beta] }
        await turn()
        await turn()
        expect(lists()).toBe(asked)
        await tab.stays()
        await page.getByRole('heading', { name: 'Repository monitor' }).click()
        await turn()
        await expectNotFoundPage(page, '/w/alpha/monitor')
        expect(lists()).toBe(asked + 1)
        await tab.context.close()
      }
    }
    // Each case has its own page, and three run at a time.
    const queue = Object.entries(cases)
    const lane = async () => {
      for (let next = queue.shift(); next; next = queue.shift()) await test.step(next[0], next[1])
    }
    await Promise.all([lane(), lane(), lane()])
  })

  await test.step('every kind of read can say that the workspace is gone, and a missing record says nothing', async () => {
    // One read for each way in which the pages handle a failure: with and
    // without the server's code on the error, as pages of a list, through the
    // Forum and the Companions requests, and as the permission read itself.
    const reads = [
      ['/w/alpha/', '/v1/board/lanes'],
      ['/w/alpha/tasks/gone', '/v1/tasks/gone/activity'],
      ['/w/alpha/tasks/gone', '/v1/tasks/gone/next-action'],
      ['/w/alpha/requirements', '/v1/requirements'],
      ['/w/alpha/system-design', '/v1/system-designs'],
      ['/w/alpha/decisions', '/v1/decisions'],
      ['/w/alpha/crates', '/v1/crates'],
      ['/w/alpha/inbox', '/v1/next-actions'],
      ['/w/alpha/forum', '/v1/workspaces/alpha/forum/subforums'],
      ['/w/alpha/workspace', '/v1/workspace/config'],
      ['/w/alpha/workspace', '/v1/workspaces/alpha/companions'],
      ['/w/alpha/settings', '/v1/workspaces/alpha/github-app'],
      ['/w/alpha/workspace', '/v1/me'],
    ]
    const check = async (
      { server, page, lists }: Awaited<ReturnType<typeof openPage>>,
      address: string,
      read: string,
    ) => {
      await test.step(`${read} on ${address}`, async () => {
        const before = lists()
        const missing = page.waitForResponse((response) => new URL(response.url()).pathname === read)
        let code = 'record_not_found'
        // The code stands in the body alone here, as behind a proxy that drops
        // the header.
        server.reply = ({ path, workspace }) =>
          path === read && workspace === 'alpha'
            ? { status: 404, json: { error: code, message: serverText } }
            : undefined
        await page.evaluate(openInApp, address)
        // A read that another page made a moment ago is still fresh.
        await page.evaluate(readAgain)
        await (await missing).finished()
        // A request of its own marks the moment after that answer.
        await page.evaluate(() => fetch('/v1/me').then((response) => response.text()))
        expect(lists()).toBe(before)
        await expect(page.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
        code = 'workspace_not_found'
        await page.evaluate(readAgain)
        await expect.poll(lists).toBe(before + 1)
        await expect(page).toHaveURL(address)
        await expect(page.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
        expect(lists()).toBe(before + 1)
      })
    }
    // Three pages share the rows, so that the step stays short.
    await Promise.all(
      [0, 1, 2].map(async (lane) => {
        const tab = await openPage(browser, baseURL, { workspaces: [alpha, beta] })
        await tab.page.goto('/w/alpha/monitor')
        await expect(tab.rail.getByRole('button', { name: 'Switch to Café Ops' })).toBeVisible()
        for (const [address, read] of reads.filter((_, index) => index % 3 === lane)) await check(tab, address, read)
        await tab.context.close()
      }),
    )
  })
})

// case: req-workspace-archive REQ-2
test('Archive refusal', async ({ browser, baseURL }) => {
  test.setTimeout(180_000)

  await test.step('counts that cannot be read block the archive until Retry', async () => {
    let preview: Answer | undefined
    const tab = await openPage(browser, baseURL, {
      reply: ({ path }) => (path.endsWith('/archive-preview') ? preview : undefined),
    })
    const { context, page, opener } = tab
    await page.goto('/w/alpha/workspace')
    const { dialog, input, confirm, status, alert, retry } = dialogOf(page)
    const unreadable: Answer[] = [
      { json: { unfinished_tasks: 3 } },
      { json: { live_claims: 2 } },
      { json: { unfinished_tasks: 3, live_claims: -1 } },
      { json: { unfinished_tasks: 3, live_claims: '2' } },
      { json: { unfinished_tasks: 1.5, live_claims: 2 } },
      { json: { unfinished_tasks: 2 ** 53, live_claims: 2 } },
      { json: null },
      { body: serverText },
      { status: 500, body: serverText },
      notFound,
      { status: 307, headers: { Location: '/v1/workspaces/beta/archive-preview' } },
    ]
    for (preview of unreadable) {
      await test.step(JSON.stringify(preview), async () => {
        const wrong = preview
        await opener.click()
        await expect(alert).toContainText(countsText)
        expect(await lines(alert)).toEqual([countsText, 'Retry'])
        expect(await lines(status)).toEqual([])
        await input.fill(alpha.name)
        await expect(confirm).toBeDisabled()
        await input.press('Enter')
        preview = undefined
        await retry.click()
        await expect(status).toContainText('Unfinished tasks: 3')
        await expect(alert).toHaveCount(0)
        await expect(confirm).toBeEnabled()
        // The last check before the write can fail as well.
        preview = wrong
        await confirm.click()
        await expect(alert).toContainText(countsText)
        expect(await lines(status)).toEqual([])
        await expect(confirm).toBeDisabled()
        await page.keyboard.press('Escape')
        await expect(dialog).toHaveCount(0)
      })
    }
    expect(tab.posts()).toEqual([])
    expect(tab.calls.filter((call) => call.workspace === 'beta')).toEqual([])
    preview = undefined
    await openDialog(tab)
    await input.fill(alpha.name)
    await confirm.click()
    await expect(page).toHaveURL('/')
    expect(tab.posts()).toHaveLength(1)
    await context.close()
  })

  await test.step('a new name needs to be typed again', async () => {
    const list = gate()
    let hold = false
    let listFails = false
    const renamed = 'Café Ops Two'
    const tab = await openPage(browser, baseURL, {
      reply: async ({ path }) => {
        if (path !== '/v1/workspaces') return undefined
        if (hold) await list.opened
        return listFails ? { status: 500, body: serverText } : undefined
      },
    })
    const { context, server, page } = tab
    await page.goto('/w/alpha/workspace')
    const old = await openDialog(tab)
    await old.input.fill(alpha.name)
    server.workspaces = [{ id: 'alpha', name: renamed }]
    hold = true
    const lists = tab.lists()
    await old.confirm.click()
    await expect.poll(tab.lists).toBe(lists + 1)
    await expect(old.input).toHaveValue('')
    await expect(old.confirm).toBeDisabled()
    list.open()
    const now = dialogOf(page, renamed)
    await expect(now.status).toContainText(renamedText)
    await expect(now.dialog.getByText(`Type the workspace name exactly: ${renamed}`)).toBeVisible()
    await expect(now.input).toHaveValue('')
    await now.input.fill(alpha.name)
    await expect(now.confirm).toBeDisabled()
    await now.input.press('Enter')
    expect(tab.posts()).toHaveLength(1)

    // A rename that arrives by any list read clears the text in the same way.
    await now.input.fill(renamed)
    await expect(now.confirm).toBeEnabled()
    server.workspaces = [alpha]
    await refreshList(page)
    await expect(old.status).toContainText(renamedText)
    await expect(old.input).toHaveValue('')
    expect(tab.posts()).toHaveLength(1)

    // A list that cannot be read leaves the name unknown, so Retry comes first.
    await old.input.fill(alpha.name)
    server.workspaces = [{ id: 'alpha', name: renamed }]
    listFails = true
    await old.confirm.click()
    await expect(old.alert).toContainText(nameText, { timeout: 10_000 })
    await old.input.fill(alpha.name)
    await expect(old.confirm).toBeDisabled()
    await old.input.press('Enter')
    listFails = false
    await old.retry.click()
    await expect(now.status).toContainText(renamedText)
    await expect(now.input).toHaveValue('')
    await expect(now.alert).toHaveCount(0)
    expect(tab.posts()).toHaveLength(2)

    await now.input.fill(renamed)
    await now.confirm.click()
    await expect(page).toHaveURL('/')
    expect(tab.posts().map((call) => call.body)).toEqual([
      { name: alpha.name },
      { name: alpha.name },
      { name: renamed },
    ])
    await context.close()
  })

  await test.step('a receipt from a real leap day counts', async () => {
    const tab = await openPage(browser, baseURL, {
      reply: ({ path }) =>
        path.endsWith('/archive')
          ? { json: { ...receipt('alpha'), archived_at: '2028-02-29T23:59:59.123456789Z' } }
          : undefined,
    })
    await tab.page.goto('/w/alpha/workspace')
    const { input, confirm } = await openDialog(tab)
    await input.fill(alpha.name)
    await confirm.click()
    await expect(tab.page).toHaveURL('/')
    expect(tab.posts()).toHaveLength(1)
    await tab.context.close()
  })

  await test.step('each refusal keeps the dialog, says why and repeats nothing', async () => {
    let reply: Answer | undefined
    const tab = await openPage(browser, baseURL, {
      workspaces: [alpha, beta],
      reply: ({ path }) => (path.endsWith('/archive') ? reply : undefined),
    })
    const { context, server, page, draft, rail, sent } = tab
    await page.goto('/w/alpha/workspace')
    await draft.fill('37h')
    const { dialog, input, confirm, alert, status } = await openDialog(tab)
    await input.fill(alpha.name)
    const refused = (code: number, error = 'refused'): Answer => ({
      status: code,
      json: { error, message: serverText },
    })
    const good = receipt('alpha')
    const cases: Array<[Answer, string]> = [
      [refused(401), 'Your session ended. Sign in again.'],
      [refused(403), 'Conveyor could not verify your request. Reload the page.'],
      [notFound, 'Conveyor cannot find this workspace or you no longer have access.'],
      [refused(400), requestText],
      [refused(400, 'workspace_name_mismatch'), requestText],
      [refused(413), requestText],
      [refused(500), 'Conveyor could not archive this workspace. Try again.'],
      [{ status: 503, body: serverText }, 'Conveyor could not archive this workspace. Try again.'],
      [refused(409), unconfirmedText],
      [{ abort: true }, unconfirmedText],
      [{ json: { ...good, id: 'beta' } }, unconfirmedText],
      [{ json: { ...good, archived: false } }, unconfirmedText],
      [{ json: { ...good, archived_at: '2026-12-24T10:00:00+01:00' } }, unconfirmedText],
      // Times that a browser's parser refuses or silently moves to another day.
      ...['2026-13-41T10:00:00Z', '2026-02-30T10:00:00Z', '2026-02-29T10:00:00Z', '2026-12-24T24:00:00Z'].map(
        (time): [Answer, string] => [{ json: { ...good, archived_at: time } }, unconfirmedText],
      ),
      [{ json: { ...good, archived_by: '' } }, unconfirmedText],
      [{ status: 201, json: good }, unconfirmedText],
      [{ json: null }, unconfirmedText],
      [{ body: serverText }, unconfirmedText],
      ...[302, 307, 308].map((code): [Answer, string] => [
        { status: code, headers: { Location: '/v1/workspaces/beta/archive' } },
        unconfirmedText,
      ]),
    ]
    const state = async () => ({
      ...(await storage(page)),
      draft: await draft.inputValue(),
      rail: await railNames(rail),
      address: page.url(),
      name: await input.inputValue(),
      counts: await lines(status),
    })
    const before = await state()
    expect(before.draft).toBe('37h')
    for (const [index, [next, text]] of cases.entries()) {
      await test.step(`${index}: ${JSON.stringify(next)}`, async () => {
        reply = next
        // A mismatch clears the field, so the name is typed for each case.
        await input.fill(alpha.name)
        await confirm.click()
        await expect.poll(() => tab.posts().length).toBe(index + 1)
        await expect(alert).toHaveText(text)
        await expect(status).not.toContainText('Checking the counts…')
        await expect(input).toBeFocused()
        await expect(dialog).not.toContainText(serverText)
        await expect(input).toHaveValue(text === requestText && index === 4 ? '' : alpha.name)
        await input.fill(alpha.name)
        expect(await state()).toEqual(before)
      })
    }
    // Every write went to the workspace it was meant for. A plain request
    // shows that the browser follows the same redirect when it is let.
    expect(tab.posts().filter((call) => call.workspace !== 'alpha')).toEqual([])
    await page.evaluate(() =>
      fetch('/v1/workspaces/alpha/archive', { method: 'POST', body: '{}' }).catch(() => undefined),
    )
    expect(tab.posts().filter((call) => call.workspace === 'beta')).toHaveLength(1)
    const posts = tab.posts().length
    expect(sent('PUT', '/v1/workspace/config')).toBe(0)

    // Leaving the dialog after a refusal keeps the draft of the page.
    await dialog.getByRole('button', { name: 'Cancel' }).click()
    await expect(tab.opener).toBeFocused()
    await expect(draft).toHaveValue('37h')

    // A not-found answer keeps the dialog while the list has the workspace.
    // The page goes with the first list that does not.
    reply = notFound
    await openDialog(tab)
    await input.fill(alpha.name)
    await confirm.click()
    await expect(alert).toHaveText('Conveyor cannot find this workspace or you no longer have access.')
    await refreshList(page)
    await expect.poll(tab.lists).toBeGreaterThan(1)
    await expect(alert).toBeVisible()
    server.workspaces = [beta]
    await refreshList(page)
    await expectNotFoundPage(page, '/w/alpha/workspace')
    await expect(dialog).toHaveCount(0)
    expect(tab.posts()).toHaveLength(posts + 1)
    await context.close()
  })
})
