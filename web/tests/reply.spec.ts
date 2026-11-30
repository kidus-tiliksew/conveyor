// The reply page and the reply-link panel of the crate page
// (component-reply-links v2 invariants 6, 13 to 15, and 18;
// feature-production-feedback-people v2 PE-6; req-production-feedback AC-9.1
// to AC-9.4 and AC-9.6; req-security-boundaries AC-1.6 and AC-2.8). A fake
// server answers the two public routes and the two acts in the shapes
// internal/httpapi/reply_link.go and reply_link_public.go write. Every link
// value, message, and name is synthetic.
import { type BrowserContext, expect, type Page, type Request, type Route, test } from '@playwright/test'
import type { CrateDetail, CrateReplyLink } from '../src/lib/types'
import { callerIdentity } from './helpers/caller-identity'
import { withQueryClient } from './helpers/query-client'
import { crate, mockReportServer, now } from './reports-fixtures'

const linkValue = 'cv_reply_reply_AbCdEfGhIjKlMnOp_c3ludGhldGljLXNlY3JldC1mb3ItdGVzdHMtb25seS0wMQ'
const hostileName = '<img src=x onerror="window.__replyInjected=1"> Billing & refunds'
const notFoundSentence = 'This reply link may have stopped working. Ask the person who gave it to you for a new link.'

// The answer of one public request: a status with a JSON body, or no answer.
type PublicAnswer = { status: number; json?: unknown; body?: string } | 'abort'

interface PublicServer {
  // Every request under /v1/, with its method and path.
  v1: Array<{ method: string; path: string }>
  // The body of each message, in order.
  messages: unknown[]
  form: PublicAnswer[]
  send: PublicAnswer[]
}

// The answer an unclaimed /v1 path gives, which a link that is not active
// repeats (component-reply-links invariant 10).
const notFound: PublicAnswer = { status: 404, body: '404 page not found\n' }

// Serves the two public routes from queues of answers. The form route answers
// 200 with the hostile crate name and the message route 202, unless a queue
// names another answer. Any other /v1/ request is recorded and answered 404,
// so a test that asserts the requests sees it.
async function servePublic(target: Page | BrowserContext, answers: Partial<Pick<PublicServer, 'form' | 'send'>> = {}) {
  const server: PublicServer = { v1: [], messages: [], form: answers.form ?? [], send: answers.send ?? [] }
  await target.route('**/v1/**', async (route: Route) => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    server.v1.push({ method: request.method(), path })
    let answer: PublicAnswer = notFound
    if (path === '/v1/reply/form' && request.method() === 'POST')
      answer = server.form.shift() ?? { status: 200, json: { crate_name: hostileName } }
    if (path === '/v1/reply/messages' && request.method() === 'POST') {
      server.messages.push(request.postDataJSON())
      answer = server.send.shift() ?? { status: 202, json: {} }
    }
    if (answer === 'abort') return route.abort('connectionreset')
    if (answer.json !== undefined) return route.fulfill({ status: answer.status, json: answer.json })
    return route.fulfill({ status: answer.status, contentType: 'text/plain', body: answer.body ?? '' })
  })
  return server
}

const replyPage = (page: Page) => page.locator('[data-reply-state]')
const textField = (page: Page) => page.getByRole('textbox', { name: 'Message' })

async function openForm(page: Page, value = linkValue) {
  await page.goto(`/reply#${value}`)
  await expect(page.locator('[data-reply-crate]')).toBeVisible()
}

async function writeDraft(page: Page, type: 'A problem' | 'A request', text: string) {
  await page.getByRole('radio', { name: type }).check()
  await textField(page).fill(text)
}

test.describe('the reply page', () => {
  test('shows the crate name as text, no choice made, a count, and only the form controls', async ({ page }) => {
    const server = await servePublic(page)
    await openForm(page)
    // The crate's name prints as plain text (invariant 13).
    await expect(page.getByRole('heading', { level: 1 })).toHaveText(hostileName)
    await expect(page.locator('[data-reply-crate] img')).toHaveCount(0)
    expect(await page.evaluate(() => (window as unknown as Record<string, unknown>).__replyInjected)).toBeUndefined()
    // Neither choice is made (invariant 14).
    await expect(page.getByRole('radio')).toHaveCount(2)
    for (const name of ['A problem', 'A request']) await expect(page.getByRole('radio', { name })).not.toBeChecked()
    // One text field, one control that sends, and nothing else: no field
    // that asks who the sender is, no file, no navigation, and no link.
    await expect(page.getByRole('textbox')).toHaveCount(1)
    await expect(page.getByRole('button')).toHaveCount(1)
    await expect(page.getByRole('button', { name: 'Send' })).toBeVisible()
    await expect(page.locator('input:not([type=radio])')).toHaveCount(0)
    await expect(page.getByRole('link')).toHaveCount(0)
    await expect(page.getByRole('navigation')).toHaveCount(0)
    // The count is in characters as the server counts them: code points
    // after the white space at the ends is removed.
    const count = page.locator('[data-reply-count]')
    await expect(count).toHaveText('0 of 2,000 characters')
    await textField(page).fill('  héllo 👋🏽  ')
    await expect(count).toHaveText('8 of 2,000 characters')
    // The page judges a draft by the server's rules: Go's strings.TrimSpace
    // at the ends, code points, 1 to 2,000. A draft the server would refuse is
    // not sent, a draft it would take is sent as typed, and the text stays.
    // JavaScript's trim removes U+FEFF, which Go keeps, and keeps U+0085,
    // which Go removes.
    const bom = String.fromCharCode(0xfeff)
    const nel = String.fromCharCode(0x85)
    const rows: Array<{ type?: 'A problem'; text: string; count: string; notice?: string }> = [
      { text: 'A message with no choice', count: '24 of 2,000 characters', notice: 'Choose a problem or a request.' },
      { type: 'A problem', text: '   ', count: '0 of 2,000 characters', notice: 'Write a message.' },
      { type: 'A problem', text: `${nel} ${nel}`, count: '0 of 2,000 characters', notice: 'Write a message.' },
      {
        type: 'A problem',
        text: '🙂'.repeat(2_001),
        count: '2,001 of 2,000 characters',
        notice: 'The message is longer than 2,000 characters. Make it shorter.',
      },
      // Go keeps U+FEFF, so the server takes a draft of it alone.
      { type: 'A problem', text: bom, count: '1 of 2,000 characters' },
      // Go removes U+0085 at the ends, so 2,000 characters between them fit.
      { type: 'A problem', text: `${nel}${'x'.repeat(2_000)}${nel}`, count: '2,000 of 2,000 characters' },
    ]
    for (const row of rows) {
      const name = JSON.stringify(row.text.slice(0, 12))
      if (row.type) await page.getByRole('radio', { name: row.type }).check()
      await textField(page).fill(row.text)
      await expect(count, name).toHaveText(row.count)
      await page.getByRole('button', { name: 'Send' }).click()
      if (row.notice) await expect(page.locator('[data-reply-notice]'), name).toHaveText(row.notice)
      else await expect(replyPage(page), name).toHaveAttribute('data-reply-state', 'sent')
      // The draft stays on screen as the person typed it.
      await expect(textField(page), name).toHaveValue(row.text)
      if (!row.notice) await page.getByRole('button', { name: 'Write another' }).click()
    }
    // Only the two drafts the server takes were sent, each with the white
    // space that Go trims removed, while the screen kept the draft as typed.
    expect(server.messages).toEqual([
      { link: linkValue, type: 'problem', text: bom },
      { link: linkValue, type: 'problem', text: 'x'.repeat(2_000) },
    ])
    // An edit of the field or of the choice ends a refusal of the draft.
    const edits: Array<{ refuse: () => Promise<void>; edit: () => Promise<void>; notice: string }> = [
      {
        refuse: async () => {
          await page.getByRole('radio', { name: 'A problem' }).check()
          await textField(page).fill('   ')
        },
        edit: () => textField(page).press('x'),
        notice: 'Write a message.',
      },
      {
        refuse: async () => {
          await page.reload()
          await expect(page.locator('[data-reply-crate]')).toBeVisible()
          await textField(page).fill('A message with no choice')
        },
        edit: () => page.getByRole('radio', { name: 'A request' }).check(),
        notice: 'Choose a problem or a request.',
      },
    ]
    for (const row of edits) {
      await row.refuse()
      await page.getByRole('button', { name: 'Send' }).click()
      await expect(page.locator('[data-reply-notice]'), row.notice).toHaveText(row.notice)
      await row.edit()
      await expect(page.locator('[data-reply-notice]'), row.notice).toHaveCount(0)
    }
    expect(server.messages).toHaveLength(2)
  })

  test('sends one message and keeps the text in the sent state until Write another', async ({ page }) => {
    const server = await servePublic(page)
    await openForm(page)
    await writeDraft(page, 'A request', '  Please add a PDF copy of each invoice.  ')
    await page.getByRole('button', { name: 'Send' }).dblclick()
    await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'sent')
    // One request, with exactly the three fields of the route.
    expect(server.messages).toEqual([
      { link: linkValue, type: 'request', text: 'Please add a PDF copy of each invoice.' },
    ])
    await expect(page.locator('[data-reply-notice]')).toHaveText(
      'Conveyor received your message. Your text stays below until you write another.',
    )
    await expect(textField(page)).toHaveValue('  Please add a PDF copy of each invoice.  ')
    await expect(textField(page)).toHaveAttribute('readonly', '')
    await expect(page.getByRole('button', { name: 'Send' })).toHaveCount(0)
    await page.getByRole('button', { name: 'Write another' }).click()
    await expect(textField(page)).toHaveValue('')
    await expect(textField(page)).toBeFocused()
    for (const name of ['A problem', 'A request']) await expect(page.getByRole('radio', { name })).not.toBeChecked()
    await expect(page.getByRole('button', { name: 'Send' })).toBeEnabled()
    expect(server.messages).toHaveLength(1)
  })

  test('each refusal keeps the typed text and sends again only when the person acts', async ({ page }) => {
    const server = await servePublic(page)
    await openForm(page)
    const text = 'The invoice email never arrived.'
    await writeDraft(page, 'A problem', text)
    const rows: Array<{ answer: PublicAnswer; state: string; notice: string; button: string }> = [
      {
        answer: {
          status: 400,
          json: { error: 'invalid_message', field: 'type', message: 'must be problem or request' },
        },
        state: 'refused',
        notice: 'The choice must be problem or request.',
        button: 'Send',
      },
      {
        answer: {
          status: 400,
          json: { error: 'invalid_message', field: 'text', message: 'must not hold a NUL character' },
        },
        state: 'refused',
        notice: 'The message must not hold a NUL character.',
        button: 'Send',
      },
      {
        answer: { status: 429, json: { error: 'too_many_requests', message: 'Too many requests.' } },
        state: 'too_many',
        notice: 'Too many messages were sent. Your text is still here. Try again later.',
        button: 'Send',
      },
      ...[
        { status: 503, json: { error: 'busy', message: 'Busy.' } },
        { status: 503, json: { error: 'retryable', message: 'Send again.' } },
        { status: 413, body: 'request body too large' },
        { status: 500, body: 'internal server error' },
        'abort' as const,
      ].map((answer) => ({
        answer,
        state: 'unavailable',
        notice:
          'Conveyor did not confirm your message. It may not have arrived. Your text is still here, so you can send it again.',
        button: 'Send again',
      })),
    ]
    for (const [index, row] of rows.entries()) {
      server.send.push(row.answer)
      await page.getByRole('button', { name: index === 0 ? 'Send' : rows[index - 1].button }).click()
      const name = `row ${index}: ${row.state}`
      await expect(replyPage(page), name).toHaveAttribute('data-reply-state', row.state)
      await expect(page.locator('[data-reply-notice]'), name).toHaveText(row.notice)
      await expect(textField(page), name).toHaveValue(text)
      await expect(page.getByRole('radio', { name: 'A problem' }), name).toBeChecked()
      await expect(page.getByRole('button', { name: row.button }), name).toBeEnabled()
      // Nothing is sent again by itself.
      await page.waitForTimeout(300)
      expect(server.messages, name).toHaveLength(index + 1)
    }
    // An edit keeps the notice that the message may not have arrived.
    await textField(page).press('End')
    await textField(page).press('Space')
    await expect(page.locator('[data-reply-notice]')).toHaveText(rows[rows.length - 1].notice)
    // The person sends again, and it arrives.
    await page.getByRole('button', { name: 'Send again' }).click()
    await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'sent')
    expect(server.messages).toHaveLength(rows.length + 1)
  })

  test('a link that is not active shows the not-found heading on the first read and while the person types', async ({
    page,
  }) => {
    // On the first read: no form and no message request.
    const first = await servePublic(page, { form: [notFound] })
    await page.goto(`/reply#${linkValue}`)
    await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'not-found')
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Page not found')
    await expect(replyPage(page)).toContainText(notFoundSentence)
    // The reply page has its own sentence, not the one about the workspace rail.
    await expect(page.getByText('Choose a workspace from the left rail.')).toHaveCount(0)
    await expect(page.getByRole('textbox')).toHaveCount(0)
    expect(first.v1).toEqual([{ method: 'POST', path: '/v1/reply/form' }])

    // An address with no fragment asks nothing at all.
    first.v1.length = 0
    await page.goto('/reply')
    await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'not-found')
    expect(first.v1).toEqual([])

    // The link stops working while the person types: the send answers 404,
    // and the page keeps the text so the person can copy it.
    await page.unrouteAll()
    const typing = await servePublic(page, { send: [notFound] })
    await openForm(page)
    await writeDraft(page, 'A problem', 'Written while the link was revoked.')
    await page.getByRole('button', { name: 'Send' }).click()
    await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'not-found')
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Page not found')
    await expect(replyPage(page)).toContainText(notFoundSentence)
    await expect(page.getByRole('textbox', { name: 'Your text, so you can copy it' })).toHaveValue(
      'Written while the link was revoked.',
    )
    await expect(page.getByRole('button')).toHaveCount(0)
    expect(typing.messages).toHaveLength(1)
  })

  test('a failed form read offers Try again, which reads once', async ({ page }) => {
    const server = await servePublic(page, {
      form: [{ status: 503, json: { error: 'busy', message: 'Busy.' } }, 'abort', { status: 429, json: {} }],
    })
    await page.goto(`/reply#${linkValue}`)
    const rows = [
      { state: 'read-failed', text: 'Conveyor did not answer. Check your connection and try again.' },
      { state: 'read-failed', text: 'Conveyor did not answer. Check your connection and try again.' },
      { state: 'read-too-many', text: 'Too many requests came from your network. Try again later.' },
    ]
    for (const [index, row] of rows.entries()) {
      if (index > 0) await page.getByRole('button', { name: 'Try again' }).click()
      await expect(replyPage(page)).toHaveAttribute('data-reply-state', row.state)
      await expect(page.getByRole('heading', { level: 1 })).toHaveText('Could not open the form')
      await expect(page.getByRole('alert')).toHaveText(row.text)
      await page.waitForTimeout(300)
      expect(server.v1.filter((item) => item.path === '/v1/reply/form')).toHaveLength(index + 1)
    }
    await page.getByRole('button', { name: 'Try again' }).click()
    await expect(page.getByRole('heading', { level: 1 })).toHaveText(hostileName)
    expect(server.v1).toHaveLength(4)
  })

  test('requests only the two public routes under /v1/ and nothing from another origin, signed in or out', async ({
    browser,
    baseURL,
  }) => {
    const origin = new URL(baseURL ?? '').origin
    const seen: Record<string, string> = {}
    // The router keeps a trailing slash, so `/reply/` is the same page.
    const visits = [
      { signedIn: false, path: '/reply' },
      { signedIn: true, path: '/reply' },
      { signedIn: false, path: '/reply/' },
    ]
    for (const { signedIn, path } of visits) {
      const name = `${signedIn ? 'signed in' : 'signed out'} at ${path}`
      const context = await browser.newContext({ baseURL })
      // A synthetic session cookie on the dashboard's origin, as a member's
      // browser holds one.
      if (signedIn) await context.addCookies([{ name: 'conveyor_session', value: 'synthetic-session', url: origin }])
      const requests: Request[] = []
      context.on('request', (request) => requests.push(request))
      // The message answers 503, so the page holds a failed send.
      const server = await servePublic(context, { send: [{ status: 503, json: { error: 'busy', message: 'Busy.' } }] })
      const page = await context.newPage()
      await page.goto(`${path}#${linkValue}`)
      await expect(page.locator('[data-reply-crate]'), name).toBeVisible()
      await writeDraft(page, 'A problem', 'A message for the request test.')
      await page.getByRole('button', { name: 'Send' }).click()
      await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'unavailable')
      // Focus, visibility, and reconnect start no request by themselves.
      await page.evaluate(() => {
        window.dispatchEvent(new Event('focus'))
        document.dispatchEvent(new Event('visibilitychange'))
        window.dispatchEvent(new Event('offline'))
        window.dispatchEvent(new Event('online'))
      })
      await page.waitForTimeout(1_000)

      // Under /v1/: one form read and one message, and nothing else.
      const v1 = requests.filter((request) => new URL(request.url()).pathname.startsWith('/v1/'))
      expect(
        v1.map((request) => `${request.method()} ${new URL(request.url()).pathname}`),
        name,
      ).toEqual(['POST /v1/reply/form', 'POST /v1/reply/messages'])
      expect(server.v1, name).toHaveLength(2)
      // Nothing from another origin.
      expect(
        requests.map((request) => new URL(request.url()).origin).filter((other) => other !== origin),
        name,
      ).toEqual([])
      for (const request of v1) {
        const headers = await request.allHeaders()
        expect(headers.cookie, name).toBeUndefined()
        expect(headers.authorization, name).toBeUndefined()
        expect(headers['x-workspace-id'], name).toBeUndefined()
        expect(headers['x-conveyor-csrf'], name).toBeUndefined()
        expect(headers.referer, name).toBeUndefined()
        // The value travels only in the body.
        expect(request.url(), name).not.toContain(linkValue)
        expect(Object.values(headers).join('\n'), name).not.toContain(linkValue)
      }
      expect(v1[0].postDataJSON(), name).toEqual({ link: linkValue })
      expect(v1[1].postDataJSON(), name).toEqual({
        link: linkValue,
        type: 'problem',
        text: 'A message for the request test.',
      })
      // The address keeps its fragment, and the page redirected nowhere.
      expect(page.url(), name).toBe(`${origin}${path}#${linkValue}`)
      seen[name] = await page.locator('main').innerText()
      await context.close()
    }
    // A person who is signed in sees the same page, and so does `/reply/`.
    expect(new Set(Object.values(seen)).size).toBe(1)
  })
})

// A crate read's reply link, as the server serves it.
const servedLink = (id: string): CrateReplyLink => ({
  id,
  created_by: 'user:usr_operator',
  created_at: '2026-11-27T11:30:00Z',
})

interface PanelServer {
  acts: Array<{ method: string; workspace: string | null }>
  // The answer of the next act, or the default rules when the queue is empty.
  answers: Array<{ status: number; json?: unknown } | 'abort'>
  crate: CrateDetail
  activity(): Promise<void>
  // Holds every crate read, and every act answer, until the promise settles.
  readGate: Promise<void> | null
  actGate: Promise<void> | null
  // The caller's role on the next identity read.
  role: 'operator' | 'contributor'
  // Fails every crate read while true.
  failReads: boolean
}

// The crate page with its reply-link acts. A create mints the next synthetic
// value and stores only the link's metadata on the crate read, as the server
// does; a revoke clears it. The members read names the creator.
async function servePanel(
  page: Page,
  options: { role?: 'operator' | 'contributor'; state?: 'open' | 'closed'; link?: CrateReplyLink | null } = {},
): Promise<PanelServer> {
  const detail = { ...crate([]), state: options.state ?? 'open', reply_link: options.link ?? null } as CrateDetail
  const reports = await mockReportServer(page, { role: options.role ?? 'operator', crate: detail })
  let minted = 0
  const server: PanelServer = {
    acts: [],
    answers: [],
    get crate() {
      return reports.crate
    },
    set crate(value) {
      reports.crate = value
    },
    activity: () => reports.stream.activity(),
    readGate: null,
    actGate: null,
    role: options.role ?? 'operator',
    failReads: false,
  }
  await page.route(
    (url) => url.pathname === '/v1/me',
    (route) => route.fulfill({ json: callerIdentity({ id: 'usr_operator', role: server.role }, route.request()) }),
  )
  await page.route(
    (url) => url.pathname === '/v1/crates/crate-billing',
    async (route) => {
      if (route.request().method() !== 'GET') return route.fallback()
      if (server.readGate) await server.readGate
      if (server.failReads) return route.fulfill({ status: 500, json: { error: 'internal error' } })
      // A read the page cancelled has no one to answer.
      return route.fulfill({ json: reports.crate }).catch(() => undefined)
    },
  )
  await page.route('**/v1/workspaces/demo/members', (route) =>
    route.fulfill({
      json: [
        {
          workspace_id: 'demo',
          user_id: 'usr_operator',
          display_name: 'Dana Ops',
          role: 'operator',
          created_at: '2026-11-01T09:00:00Z',
        },
      ],
    }),
  )
  await page.route(
    (url) => url.pathname === '/v1/crates/crate-billing/reply-link',
    async (route) => {
      const request = route.request()
      server.acts.push({ method: request.method(), workspace: new URL(request.url()).searchParams.get('workspace_id') })
      if (server.actGate) await server.actGate
      const answer = server.answers.shift()
      if (answer === 'abort') return route.abort('connectionreset')
      if (answer) return route.fulfill(answer)
      if (request.method() === 'DELETE') {
        reports.crate = { ...reports.crate, reply_link: null }
        return route.fulfill({ status: 204 })
      }
      minted++
      const link = { ...servedLink(`reply_Minted${String(minted).padStart(10, '0')}`), created_at: mintedAt(minted) }
      reports.crate = { ...reports.crate, reply_link: link }
      return route.fulfill({
        status: 201,
        headers: { 'Cache-Control': 'no-store' },
        json: { ...link, value: `cv_reply_${link.id}_c3ludGhldGljLXZhbHVlLW51bWJlci0${minted}` },
      })
    },
  )
  return server
}

// Each minted link has its own creation time, so a test can tell which
// create answer the panel shows.
const mintedAt = (minted: number) => new Date(now.getTime() - minted * 60_000).toISOString()

const panel = (page: Page) => page.getByRole('region', { name: 'Reply link' })
const mintedAddress = (page: Page, minted: number) =>
  `${new URL(page.url()).origin}/reply#cv_reply_reply_Minted${String(minted).padStart(10, '0')}_c3ludGhldGljLXZhbHVlLW51bWJlci0${minted}`

// The crate page also mounts the three.js scene of its line, which is a
// second React root. The query client probe keeps the last committed root,
// so this keeps only commits of the application's own root, the one in
// `#root`, where the QueryClientProvider is.
// It is one init script, because Playwright does not order separate init
// scripts. It installs the same hook as installQueryClientProbe, which
// withQueryClient reads, with the filter inside it.
async function installAppProbe(page: Page) {
  await page.addInitScript(() => {
    const target = window as unknown as Record<string, unknown>
    if (target.__REACT_DEVTOOLS_GLOBAL_HOOK__) return
    const renderers = new Map<number, unknown>()
    target.__REACT_DEVTOOLS_GLOBAL_HOOK__ = {
      renderers,
      supportsFiber: true,
      isDisabled: false,
      inject(renderer: unknown) {
        const id = renderers.size + 1
        renderers.set(id, renderer)
        return id
      },
      onCommitFiberRoot(_id: number, root: { containerInfo?: unknown }) {
        if (root.containerInfo === document.getElementById('root')) target.__conveyorFiberRoot = root
      },
      onCommitFiberUnmount() {},
      onPostCommitFiberRoot() {},
      onScheduleFiberRoot() {},
      checkDCE() {},
    }
  })
}

// A gate that holds answers until `open` runs.
function hold() {
  let open = () => {}
  const promise = new Promise<void>((resolve) => {
    open = resolve
  })
  return { promise, open }
}

// Reads the caller's identity again the way the page already does: the
// identity is a slow read that stays fresh for five minutes, and the page
// reads it again when the person comes back to the tab after that. The test
// lets that time pass on the page's clock and shows the tab again. Only the
// server's answer changes the identity, never the cache.
async function readIdentityAgain(page: Page) {
  await page.clock.fastForward('05:01')
  await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')))
}

// Changes the latest successful read in the cache and clicks a panel control
// in the same task, before React renders the change, so only the handler's
// own check can stop the act.
// The changes: the capability is lost; the crate closes; the crate has no
// link; the crate has another link; the capability is lost and given back,
// both before React renders. An empty `button` clicks nothing.
type CacheChange = 'capability' | 'closed' | 'nolink' | 'otherlink' | 'flicker'

async function changeThenClick(page: Page, change: CacheChange, button: string, inDialog: boolean) {
  await withQueryClient(
    page,
    (client, arg) => {
      const cache = client as unknown as {
        getQueryData(key: readonly unknown[]): Record<string, unknown> | undefined
        setQueryData(key: readonly unknown[], data: unknown): unknown
      }
      const identityKey = ['caller-identity', 'demo']
      const crateKey = ['crates', 'demo', 'detail', 'crate-billing']
      if (arg.change === 'capability' || arg.change === 'flicker') {
        const identity = cache.getQueryData(identityKey) ?? {}
        const capabilities = (identity.capabilities as string[] | undefined) ?? []
        cache.setQueryData(identityKey, {
          ...identity,
          capabilities: capabilities.filter((item) => item !== 'create_tasks'),
        })
        if (arg.change === 'flicker') cache.setQueryData(identityKey, identity)
      } else if (arg.change === 'closed') {
        cache.setQueryData(crateKey, { ...cache.getQueryData(crateKey), state: 'closed' })
      } else {
        const other = { id: 'reply_CacheOnly0001', created_by: 'user:usr_operator', created_at: '2026-11-27T11:00:00Z' }
        cache.setQueryData(crateKey, {
          ...cache.getQueryData(crateKey),
          reply_link: arg.change === 'nolink' ? null : other,
        })
      }
      if (!arg.button) return
      const target = [...document.querySelectorAll('button')].find(
        (item) => item.textContent?.trim() === arg.button && Boolean(item.closest('[role=dialog]')) === arg.inDialog,
      )
      if (!target) throw new Error(`no button ${arg.button}`)
      target.click()
    },
    { change, button, inDialog },
  )
}

// Reads the identity and the crate again from the server, which ends a
// change that changeThenClick made only in the cache: the identity as
// readIdentityAgain does, and the crate through the workspace change stream.
async function readAllAgain(page: Page, server: PanelServer) {
  await readIdentityAgain(page)
  await server.activity()
}

async function openCrate(page: Page) {
  await page.goto('/w/demo/crates/crate-billing')
  await expect(panel(page)).toBeVisible()
}

// Whether the page holds a minted value anywhere but the panel: the Query
// cache, the Mutation cache, or browser storage.
async function valueOutsidePanel(page: Page) {
  const caches = await withQueryClient(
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
          .map((mutation) => [mutation.state.data, mutation.state.variables]),
      ]),
    null,
  )
  const storage = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }]))
  return /cv_reply_/.test(caches) || /cv_reply_/.test(storage)
}

test.describe('the reply-link panel', () => {
  test('shows every viewer the state, and offers acts only to a user who may create tasks', async ({ browser }) => {
    test.setTimeout(90_000)
    const rows: Array<{
      role: 'operator' | 'contributor'
      state: 'open' | 'closed'
      link: boolean
      buttons: string[]
      reopen: boolean
    }> = [
      { role: 'operator', state: 'open', link: false, buttons: ['Create a reply link'], reopen: false },
      { role: 'operator', state: 'open', link: true, buttons: ['Create a new link', 'Revoke link'], reopen: false },
      { role: 'operator', state: 'closed', link: false, buttons: [], reopen: true },
      { role: 'operator', state: 'closed', link: true, buttons: ['Revoke link'], reopen: false },
      { role: 'contributor', state: 'open', link: true, buttons: [], reopen: false },
      { role: 'contributor', state: 'closed', link: false, buttons: [], reopen: false },
    ]
    for (const row of rows) {
      const name = `${row.role}, ${row.state}, ${row.link ? 'a link' : 'no link'}`
      const context = await browser.newContext()
      const page = await context.newPage()
      await page.clock.setFixedTime(now)
      await servePanel(page, {
        role: row.role,
        state: row.state,
        link: row.link ? servedLink('reply_Existing0001') : null,
      })
      await openCrate(page)
      const state = panel(page).locator('[data-reply-link-state]')
      if (row.link)
        await expect(state, name).toHaveText('This crate has a reply link. Dana Ops created it 30 minutes ago.')
      else await expect(state, name).toHaveText('This crate has no reply link.')
      await expect(panel(page).getByRole('button'), name).toHaveText(row.buttons)
      await expect(panel(page).getByText('Reopen the crate to create a reply link.'), name).toHaveCount(
        row.reopen ? 1 : 0,
      )
      // The read holds no value, so the panel shows none.
      await expect(panel(page).locator('[data-reply-link-fresh]'), name).toHaveCount(0)
      await context.close()
    }
  })

  test('creates a link and shows it once, with a control that copies it', async ({ page, context }) => {
    await context.grantPermissions(['clipboard-read', 'clipboard-write'])
    await installAppProbe(page)
    const server = await servePanel(page)
    await openCrate(page)
    // With no link known, Create reads the crate first. The refresh after the
    // create is then held: the create answer alone proves that the crate has
    // a link.
    const act = hold()
    server.actGate = act.promise
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect.poll(() => server.acts.length).toBe(1)
    const refresh = hold()
    server.readGate = refresh.promise
    server.actGate = null
    act.open()
    const fresh = panel(page).locator('[data-reply-link-fresh]')
    await expect(fresh.locator('[data-reply-link-address]')).toHaveText(mintedAddress(page, 1))
    await expect(fresh).toContainText('Copy this link now. Conveyor will not show it again.')
    expect(server.acts).toEqual([{ method: 'POST', workspace: 'demo' }])
    await expect(panel(page).locator('[data-reply-link-state]')).toContainText('This crate has a reply link.')
    // A second create before the refresh returns asks first.
    await panel(page).getByRole('button', { name: 'Create a new link' }).click()
    const dialog = page.getByRole('dialog', { name: 'Replace the reply link' })
    await expect(dialog).toContainText('The current link stops working when you create a new one.')
    await dialog.getByRole('button', { name: 'Cancel' }).click()
    expect(server.acts).toHaveLength(1)
    // The refresh names the same link: the value stays.
    server.readGate = null
    refresh.open()
    await expect(panel(page).locator('[data-reply-link-state]')).toContainText('Dana Ops created it')
    await expect(fresh.locator('[data-reply-link-address]')).toHaveText(mintedAddress(page, 1))
    await fresh.getByRole('button', { name: 'Copy link' }).click()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(mintedAddress(page, 1))
    // A copy of the first value answers only after a create while a value is
    // shown asks first and shows the second value: the late answer marks
    // nothing on the second value.
    await page.evaluate(() => {
      const target = window as unknown as Record<string, unknown>
      navigator.clipboard.writeText = () =>
        new Promise<void>((resolve) => {
          target.__releaseCopy = resolve
        })
    })
    await fresh.getByRole('button', { name: 'Copy link' }).click()
    await panel(page).getByRole('button', { name: 'Create a new link' }).click()
    await dialog.getByRole('button', { name: 'Create a new link' }).click()
    await expect(fresh.locator('[data-reply-link-address]')).toHaveText(mintedAddress(page, 2))
    await page.evaluate(() => (window as unknown as Record<string, () => void>).__releaseCopy())
    await page.waitForTimeout(300)
    // Checked once, not retried: "Copied" would end by itself after 1.5 s.
    expect(await fresh.getByRole('button', { name: 'Copied' }).count()).toBe(0)
    await expect(fresh.locator('[data-reply-link-copy-failed]')).toHaveCount(0)
    // A copy that the browser refuses, and a browser with no Clipboard API,
    // say how to copy the link by hand.
    const refusals: Array<{ name: string; setup: () => Promise<void> }> = [
      {
        name: 'refused',
        setup: () =>
          page.evaluate(() => {
            navigator.clipboard.writeText = () => Promise.reject(new Error('denied'))
          }),
      },
      {
        name: 'no Clipboard API',
        setup: async () => {
          // A copy that works first clears the earlier message.
          await page.evaluate(() => {
            navigator.clipboard.writeText = () => Promise.resolve()
          })
          await fresh.getByRole('button', { name: 'Copy link' }).click()
          await expect(fresh.locator('[data-reply-link-copy-failed]')).toHaveCount(0)
          await expect(fresh.getByRole('button', { name: 'Copy link' })).toBeVisible()
          await page.evaluate(() => Object.defineProperty(navigator, 'clipboard', { value: undefined }))
        },
      },
    ]
    for (const row of refusals) {
      await row.setup()
      await fresh.getByRole('button', { name: 'Copy link' }).click()
      await expect(fresh.locator('[data-reply-link-copy-failed]'), row.name).toHaveText(
        'The browser did not copy the link. Select the link above and copy it.',
      )
    }
    // The value is in no cache entry and no browser storage.
    expect(await valueOutsidePanel(page)).toBe(false)
    // A reload cannot recover it.
    await page.reload()
    await expect(panel(page).locator('[data-reply-link-state]')).toContainText('This crate has a reply link.')
    await expect(panel(page).locator('[data-reply-link-fresh]')).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('cv_reply_')
  })

  test('replacing asks first, and a later read with another link or none ends the link shown', async ({ page }) => {
    // The page's clock lets the identity's five minutes of freshness pass.
    await page.clock.install()
    await installAppProbe(page)
    const server = await servePanel(page, { link: servedLink('reply_Existing0001') })
    await openCrate(page)
    const state = panel(page).locator('[data-reply-link-state]')
    const notice = panel(page).locator('[data-reply-link-notice]')
    // With no value shown, a read that names another link, none, or a link
    // again only changes the state and says nothing more.
    const reads: Array<{ link: CrateReplyLink | null; state: string }> = [
      { link: servedLink('reply_Other00000001'), state: 'This crate has a reply link.' },
      { link: servedLink('reply_Other00000001'), state: 'This crate has a reply link.' },
      { link: null, state: 'This crate has no reply link.' },
      { link: null, state: 'This crate has no reply link.' },
      { link: servedLink('reply_Existing0001'), state: 'This crate has a reply link.' },
      { link: servedLink('reply_Existing0001'), state: 'This crate has a reply link.' },
    ]
    for (const read of reads) {
      server.crate = { ...server.crate, reply_link: read.link }
      await server.activity()
      await expect(state, read.state).toContainText(read.state)
      await expect(notice, read.state).toHaveCount(0)
    }
    const create = panel(page).getByRole('button', { name: 'Create a new link' })
    const dialog = page.getByRole('dialog', { name: 'Replace the reply link' })
    // Cancel sends nothing.
    await create.click()
    await expect(dialog).toContainText('The current link stops working when you create a new one.')
    await dialog.getByRole('button', { name: 'Cancel' }).click()
    await expect(dialog).toHaveCount(0)
    expect(server.acts).toEqual([])
    // While the confirmation is open, it follows the latest read: it stays
    // for another link, and it closes without sending when no link is known,
    // the crate closes, or the capability is lost.
    const whileOpen: Array<{
      name: string
      change: () => Promise<void>
      stays: boolean
      buttons: string[]
      restore: () => Promise<void>
    }> = [
      {
        name: 'the same link',
        change: () => server.activity(),
        stays: true,
        buttons: ['Create a new link', 'Revoke link'],
        restore: async () => {},
      },
      {
        name: 'another link',
        change: async () => {
          const createdAt = '2026-11-27T10:30:00Z'
          server.crate = {
            ...server.crate,
            reply_link: { ...servedLink('reply_Other00000002'), created_at: createdAt },
          }
          await server.activity()
          // The panel shows the replacement before the dialog is checked.
          await expect(state.locator('time')).toHaveAttribute('datetime', createdAt)
        },
        stays: true,
        buttons: ['Create a new link', 'Revoke link'],
        restore: async () => {},
      },
      {
        name: 'no link',
        change: async () => {
          server.crate = { ...server.crate, reply_link: null }
          await server.activity()
        },
        stays: false,
        buttons: ['Create a reply link'],
        restore: async () => {
          server.crate = { ...server.crate, reply_link: servedLink('reply_Existing0001') }
          await server.activity()
        },
      },
      {
        name: 'the crate closes',
        change: async () => {
          server.crate = { ...server.crate, state: 'closed' }
          await server.activity()
        },
        stays: false,
        buttons: ['Revoke link'],
        restore: async () => {
          server.crate = { ...server.crate, state: 'open' }
          await server.activity()
        },
      },
      {
        name: 'the capability is lost',
        change: async () => {
          server.role = 'contributor'
          await readIdentityAgain(page)
        },
        stays: false,
        buttons: [],
        restore: async () => {
          server.role = 'operator'
          await readIdentityAgain(page)
        },
      },
    ]
    for (const row of whileOpen) {
      await create.click()
      await expect(dialog, row.name).toBeVisible()
      await row.change()
      if (row.stays) {
        await expect(dialog, row.name).toBeVisible()
        await dialog.getByRole('button', { name: 'Cancel' }).click()
      } else await expect(dialog, row.name).toHaveCount(0)
      await expect(panel(page).getByRole('button'), row.name).toHaveText(row.buttons)
      await row.restore()
      await expect(create, row.name).toBeVisible()
      expect(server.acts, row.name).toEqual([])
    }
    // The confirmation stays inside a short, narrow window with both controls reachable.
    await page.setViewportSize({ width: 375, height: 480 })
    await create.click()
    for (const target of [
      dialog,
      dialog.getByRole('button', { name: 'Cancel' }),
      dialog.getByRole('button', { name: 'Create a new link' }),
    ]) {
      const box = await target.boundingBox()
      expect(box && box.x >= 0 && box.y >= 0 && box.x + box.width <= 375 && box.y + box.height <= 480).toBe(true)
    }
    await page.setViewportSize({ width: 1280, height: 900 })
    await dialog.getByRole('button', { name: 'Create a new link' }).click()
    const address = panel(page).locator('[data-reply-link-address]')
    await expect(address).toHaveText(mintedAddress(page, 1))

    // Another member replaced the link: the next read names another link.
    server.crate = { ...server.crate, reply_link: servedLink('reply_Somebody0002') }
    await server.activity()
    await expect(notice).toHaveText('The link shown before was replaced by a newer link. It no longer works.')
    await expect(address).toHaveCount(0)
    await expect(panel(page).getByRole('button', { name: 'Copy link' })).toHaveCount(0)
    // The notice stays through later reads, of another link or the same one.
    for (const createdAt of ['2026-11-27T10:00:00Z', '2026-11-27T10:00:00Z']) {
      server.crate = { ...server.crate, reply_link: { ...servedLink('reply_Somebody0003'), created_at: createdAt } }
      await server.activity()
      await expect(state.locator('time')).toHaveAttribute('datetime', createdAt)
      await expect(notice).toHaveText('The link shown before was replaced by a newer link. It no longer works.')
    }

    // A new link, then a read that names none: the crate closed elsewhere.
    await panel(page).getByRole('button', { name: 'Create a new link' }).click()
    await dialog.getByRole('button', { name: 'Create a new link' }).click()
    await expect(address).toHaveText(mintedAddress(page, 2))
    await expect(notice).toHaveCount(0)
    server.crate = { ...server.crate, reply_link: null }
    await server.activity()
    await expect(notice).toHaveText('The link shown before was revoked. It no longer works.')
    await expect(address).toHaveCount(0)
    await expect(state).toHaveText('This crate has no reply link.')

    // Another member revoked the link before the first read after the
    // create: that read returns the same null as the read before it, and
    // the value still ends.
    server.answers.push({
      status: 201,
      json: { ...servedLink('reply_Gone00000001'), value: 'cv_reply_reply_Gone00000001_c3ludGhldGljLWdvbmU' },
    })
    const act = hold()
    server.actGate = act.promise
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect.poll(() => server.acts.length).toBe(3)
    const refresh = hold()
    server.readGate = refresh.promise
    server.actGate = null
    act.open()
    await expect(address).toContainText('cv_reply_reply_Gone00000001_')
    await expect(notice).toHaveCount(0)
    server.readGate = null
    refresh.open()
    await expect(notice).toHaveText('The link shown before was revoked. It no longer works.')
    await expect(address).toHaveCount(0)
    await expect(state).toHaveText('This crate has no reply link.')
    await expect(page.locator('body')).not.toContainText('cv_reply_reply_Gone')

    // Revoking from the panel.
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect(address).toHaveText(mintedAddress(page, 3))
    await panel(page).getByRole('button', { name: 'Revoke link' }).click()
    await expect(notice).toHaveText('The link shown before was revoked. It no longer works.')
    await expect(address).toHaveCount(0)
    await expect(state).toHaveText('This crate has no reply link.')

    // The crate closes elsewhere while a value is shown: the close revokes
    // the link, so the read drops the value with "revoked", Create goes, and
    // the panel says to reopen the crate.
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect(address).toHaveText(mintedAddress(page, 4))
    server.crate = { ...server.crate, state: 'closed', reply_link: null }
    await server.activity()
    await expect(notice).toHaveText('The link shown before was revoked. It no longer works.')
    await expect(address).toHaveCount(0)
    await expect(panel(page).getByRole('button')).toHaveCount(0)
    await expect(panel(page).getByText('Reopen the crate to create a reply link.')).toBeVisible()
    expect(server.acts.map((act) => act.method)).toEqual(['POST', 'POST', 'POST', 'POST', 'DELETE', 'POST'])
    expect(await valueOutsidePanel(page)).toBe(false)
  })

  test('a refused, failed, or late act shows no value, and a lost capability drops the value', async ({ page }) => {
    // The page's clock lets the identity's five minutes of freshness pass.
    await page.clock.install()
    await installAppProbe(page)
    const server = await servePanel(page, { link: servedLink('reply_Existing0001') })
    await openCrate(page)
    const rows: Array<{ button: string; answer: PanelServer['answers'][number]; alert: string }> = [
      {
        button: 'Create a new link',
        answer: {
          status: 409,
          json: {
            error: 'crate_closed',
            crate_id: 'crate-billing',
            message: 'The crate is closed, so it can have no reply link.',
          },
        },
        alert: 'The crate is closed, so it can have no reply link.',
      },
      {
        button: 'Revoke link',
        answer: 'abort',
        alert: 'Conveyor did not answer. Check your connection and try again.',
      },
    ]
    for (const row of rows) {
      server.answers.push(row.answer)
      await panel(page).getByRole('button', { name: row.button }).click()
      if (row.button === 'Create a new link')
        await page.getByRole('dialog').getByRole('button', { name: 'Create a new link' }).click()
      await expect(panel(page).getByRole('alert'), row.button).toHaveText(row.alert)
      await expect(panel(page).locator('[data-reply-link-fresh]'), row.button).toHaveCount(0)
    }
    await expect(page.locator('body')).not.toContainText('cv_reply_')

    const fresh = panel(page).locator('[data-reply-link-fresh]')
    const state = panel(page).locator('[data-reply-link-state]')
    const createNew = async () => {
      await panel(page).getByRole('button', { name: 'Create a new link' }).click()
      await page.getByRole('dialog').getByRole('button', { name: 'Create a new link' }).click()
    }
    const loseCapability = async (role: 'operator' | 'contributor') => {
      server.role = role
      await readIdentityAgain(page)
      await expect(panel(page).getByRole('button', { name: 'Revoke link' })).toHaveCount(role === 'operator' ? 1 : 0)
    }
    // The capability is lost while a value is shown: the value is dropped for
    // good, and the controls go.
    await createNew()
    await expect(fresh.locator('[data-reply-link-address]')).toHaveText(mintedAddress(page, 1))
    await loseCapability('contributor')
    await expect(fresh).toHaveCount(0)
    await expect(panel(page).getByRole('button')).toHaveCount(0)
    await loseCapability('operator')
    await expect(fresh).toHaveCount(0)

    // A create answer that arrives after the capability is lost shows no
    // value. The link it made shows as the crate's link.
    let act = hold()
    server.actGate = act.promise
    await createNew()
    await loseCapability('contributor')
    server.actGate = null
    act.open()
    // The state shows the delayed create's own link before anything else is
    // checked, so the answer has been handled.
    await expect(state.locator('time')).toHaveAttribute('datetime', mintedAt(2))
    await expect(fresh).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('cv_reply_')
    await loseCapability('operator')
    await expect(fresh).toHaveCount(0)

    // The capability is lost and comes back while a create runs: the answer
    // still shows no value.
    act = hold()
    server.actGate = act.promise
    await createNew()
    await loseCapability('contributor')
    await loseCapability('operator')
    server.actGate = null
    act.open()
    await expect(state.locator('time')).toHaveAttribute('datetime', mintedAt(3))
    await expect(fresh).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('cv_reply_')

    // The loss and the regrant both land before React renders, while a
    // create runs: the answer still shows no value.
    act = hold()
    server.actGate = act.promise
    await createNew()
    await expect.poll(() => server.acts.length).toBe(6)
    await changeThenClick(page, 'flicker', '', false)
    server.actGate = null
    act.open()
    await expect(state.locator('time')).toHaveAttribute('datetime', mintedAt(4))
    await expect(fresh).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('cv_reply_')

    // The crate closes and opens again while a create runs: the answer shows
    // no value. While the act runs, Create and Revoke are disabled.
    act = hold()
    server.actGate = act.promise
    await createNew()
    await expect.poll(() => server.acts.length).toBe(7)
    await expect(panel(page).getByRole('button', { name: 'Create a new link' })).toBeDisabled()
    await expect(panel(page).getByRole('button', { name: 'Revoke link' })).toBeDisabled()
    server.crate = { ...server.crate, state: 'closed' }
    await server.activity()
    await expect(panel(page).getByRole('button', { name: 'Create a new link' })).toHaveCount(0)
    server.crate = { ...server.crate, state: 'open' }
    await server.activity()
    await expect(panel(page).getByRole('button', { name: 'Create a new link' })).toHaveCount(1)
    server.actGate = null
    act.open()
    await expect(state.locator('time')).toHaveAttribute('datetime', mintedAt(5))
    await expect(fresh).toHaveCount(0)
    await expect(page.locator('body')).not.toContainText('cv_reply_')

    // A create answer that arrives after the page left the crate records
    // nothing, and the crate page shows no value when it opens again.
    act = hold()
    server.actGate = act.promise
    await createNew()
    await page.getByRole('link', { name: 'Crates', exact: true }).first().click()
    await expect(panel(page)).toHaveCount(0)
    server.actGate = null
    act.open()
    await expect.poll(() => server.acts.length).toBe(8)
    await page.goBack()
    await expect(state).toContainText('This crate has a reply link.')
    await expect(fresh).toHaveCount(0)

    // Each control checks its condition again at the moment it would act:
    // the latest read changes in the cache and the control is clicked before
    // React renders the change.
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
    const sameTick: Array<{
      name: string
      change: CacheChange
      button: string
      inDialog: boolean
      before?: () => Promise<void>
    }> = [
      {
        name: 'the confirmation after the capability is lost',
        change: 'capability',
        button: 'Create a new link',
        inDialog: true,
        before: () => panel(page).getByRole('button', { name: 'Create a new link' }).click(),
      },
      {
        name: 'the confirmation after the crate closes',
        change: 'closed',
        button: 'Create a new link',
        inDialog: true,
        before: () => panel(page).getByRole('button', { name: 'Create a new link' }).click(),
      },
      {
        name: 'the confirmation after no link is known',
        change: 'nolink',
        button: 'Create a new link',
        inDialog: true,
        before: () => panel(page).getByRole('button', { name: 'Create a new link' }).click(),
      },
      { name: 'Create after the crate closes', change: 'closed', button: 'Create a new link', inDialog: false },
      { name: 'Revoke after the capability is lost', change: 'capability', button: 'Revoke link', inDialog: false },
      {
        name: 'Copy after the capability is lost',
        change: 'capability',
        button: 'Copy',
        inDialog: false,
        before: async () => {
          await createNew()
          await expect(fresh).toHaveCount(1)
          await page.evaluate(() => navigator.clipboard.writeText('sentinel'))
        },
      },
      {
        name: 'a shown value after the capability is lost and given back before React renders',
        change: 'flicker',
        button: '',
        inDialog: false,
        before: async () => {
          await createNew()
          await expect(fresh).toHaveCount(1)
        },
      },
      {
        name: 'Copy after a newer read names another link',
        change: 'otherlink',
        button: 'Copy',
        inDialog: false,
        before: async () => {
          await createNew()
          await expect(fresh).toHaveCount(1)
          await page.evaluate(() => navigator.clipboard.writeText('sentinel'))
        },
      },
    ]
    for (const row of sameTick) {
      await row.before?.()
      const acts = server.acts.length
      await changeThenClick(page, row.change, row.button, row.inDialog)
      await page.waitForTimeout(300)
      expect(server.acts.length, row.name).toBe(acts)
      await expect(page.getByRole('dialog'), row.name).toHaveCount(0)
      if (row.button === 'Copy') {
        expect(await page.evaluate(() => navigator.clipboard.readText()), row.name).toBe('sentinel')
        // A lost capability drops the value for good.
        if (row.change === 'capability') await expect(fresh, row.name).toHaveCount(0)
      }
      if (row.change === 'flicker') await expect(fresh, row.name).toHaveCount(0)
      await readAllAgain(page, server)
      await expect(panel(page).getByRole('button', { name: 'Revoke link' }), row.name).toBeVisible()
    }

    // Revoking a link whose value is not shown says nothing more: the notice,
    // if an earlier row left one, stays as it was.
    await expect(fresh).toHaveCount(0)
    const noticeBefore = await panel(page).locator('[data-reply-link-notice]').allInnerTexts()
    await panel(page).getByRole('button', { name: 'Revoke link' }).click()
    await expect(state).toHaveText('This crate has no reply link.')
    expect(await panel(page).locator('[data-reply-link-notice]').allInnerTexts()).toEqual(noticeBefore)

    // With no link known, Create reads the crate first. A link that someone
    // else made since the last read opens the confirmation, and a failed read
    // creates nothing.
    const acts = server.acts.length
    server.crate = { ...server.crate, reply_link: servedLink('reply_Someone000001') }
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect(page.getByRole('dialog', { name: 'Replace the reply link' })).toBeVisible()
    await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
    server.crate = { ...server.crate, reply_link: null }
    await server.activity()
    await expect(state).toHaveText('This crate has no reply link.')
    server.failReads = true
    await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
    await expect(panel(page).getByRole('alert')).toHaveText(
      'Conveyor could not read the crate, so it created no link. Try again.',
    )
    server.failReads = false
    expect(server.acts.length).toBe(acts)
    // The capability is lost with no link known: no controls, and no hint
    // to reopen. It comes back with Create.
    server.role = 'contributor'
    await readIdentityAgain(page)
    await expect(panel(page).getByRole('button')).toHaveCount(0)
    await expect(panel(page).getByText('Reopen the crate to create a reply link.')).toHaveCount(0)
    server.role = 'operator'
    await readIdentityAgain(page)
    await expect(panel(page).getByRole('button', { name: 'Create a reply link' })).toBeVisible()
    await expect(page.locator('body')).not.toContainText('cv_reply_')
    expect(await valueOutsidePanel(page)).toBe(false)
  })
})

// Screenshots for the pull request: set CONVEYOR_SCREENSHOT_DIR to a
// directory outside the checkout, such as $CONVEYOR_TASK_CACHE/tmp. They are
// never committed.
const screenshotDir = process.env.CONVEYOR_SCREENSHOT_DIR

test.describe('screenshots of the reply page and the panel', () => {
  test.skip(!screenshotDir, 'CONVEYOR_SCREENSHOT_DIR is not set')
  test('renders each changed screen at 375 px and 1280 px @reply-visual', async ({ browser, baseURL }) => {
    test.setTimeout(120_000)
    for (const width of [375, 1280]) {
      await test.step(`${width} px`, async () => {
        const context = await browser.newContext({ baseURL, viewport: { width, height: 900 } })
        await context.grantPermissions(['clipboard-read', 'clipboard-write'])
        const page = await context.newPage()
        const shot = (name: string, fullPage = true) =>
          page.screenshot({ path: `${screenshotDir}/${name}-${width}.png`, fullPage, animations: 'disabled' })

        const server = await servePublic(page, {
          form: [{ status: 200, json: { crate_name: 'Billing v2: invoices and refunds for the spring launch' } }],
        })
        await openForm(page)
        await shot('reply-form')
        await writeDraft(page, 'A problem', 'The invoice email never arrived after I paid on Tuesday.')
        await page.getByRole('button', { name: 'Send' }).click()
        await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'sent')
        await shot('reply-sent')
        await page.getByRole('button', { name: 'Write another' }).click()
        await writeDraft(page, 'A request', 'Please add a PDF copy of each invoice.')
        server.send.push({ status: 503, json: { error: 'busy', message: 'Busy.' } })
        await page.getByRole('button', { name: 'Send' }).click()
        await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'unavailable')
        await shot('reply-could-not-send')
        server.send.push({ status: 429, json: {} })
        await page.getByRole('button', { name: 'Send again' }).click()
        await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'too_many')
        await shot('reply-too-many')
        server.send.push(notFound)
        await page.getByRole('button', { name: 'Send' }).click()
        await expect(replyPage(page)).toHaveAttribute('data-reply-state', 'not-found')
        await shot('reply-not-found')
        await page.unrouteAll()

        const panelServer = await servePanel(page, { link: null })
        await page.clock.setFixedTime(now)
        await openCrate(page)
        await panel(page).scrollIntoViewIfNeeded()
        await panel(page).screenshot({ path: `${screenshotDir}/panel-none-${width}.png`, animations: 'disabled' })
        await panel(page).getByRole('button', { name: 'Create a reply link' }).click()
        await expect(panel(page).locator('[data-reply-link-address]')).toBeVisible()
        await panel(page).screenshot({ path: `${screenshotDir}/panel-fresh-${width}.png`, animations: 'disabled' })
        await panel(page).getByRole('button', { name: 'Create a new link' }).click()
        await expect(page.getByRole('dialog')).toBeVisible()
        await shot('panel-replace-dialog', false)
        await page.setViewportSize({ width, height: 480 })
        await shot('panel-replace-dialog-short', false)
        await page.setViewportSize({ width, height: 900 })
        await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
        // A copy that the browser refuses.
        await page.evaluate(() => {
          navigator.clipboard.writeText = () => Promise.reject(new Error('denied'))
        })
        await panel(page).getByRole('button', { name: 'Copy link' }).click()
        await expect(panel(page).locator('[data-reply-link-copy-failed]')).toBeVisible()
        await panel(page).screenshot({
          path: `${screenshotDir}/panel-copy-failed-${width}.png`,
          animations: 'disabled',
        })
        panelServer.crate = { ...panelServer.crate, reply_link: servedLink('reply_Somebody0002') }
        await panelServer.activity()
        await expect(panel(page).locator('[data-reply-link-notice]')).toBeVisible()
        await panel(page).screenshot({ path: `${screenshotDir}/panel-replaced-${width}.png`, animations: 'disabled' })
        await shot('crate-page-with-panel')
        await context.close()
      })
    }
  })
})
