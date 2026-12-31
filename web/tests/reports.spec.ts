// Feedback reports on the dashboard (component-feedback-reports v4
// invariants 17, 18, and 21 to 28; req-production-feedback REQ-6, REQ-7,
// AC-2.2, AC-5.3 to AC-5.5, AC-6.1 to AC-6.3, AC-7.1, AC-7.2, AC-7.4, AC-7.5;
// req-security-boundaries AC-4.1). A fake server answers in the shapes
// internal/httpapi writes (reports-fixtures.ts). The page prints what the
// served report holds and derives no state of its own.
import { expect, type Locator, type Page, test } from '@playwright/test'
import type { FeedbackFixStatus, FeedbackReport } from '../src/lib/types'
import {
  type Act,
  crate,
  crateLine,
  deploy,
  fixStatus,
  fixTask,
  gate,
  lineEvidence,
  listReads,
  mockReportServer,
  now,
  priorSignalEvidence,
  qa,
  report,
  replyMessage,
  reportReads,
  type Server,
  staging,
  task,
  taskLink,
  timingEvidence,
} from './reports-fixtures'
import { captureWidths } from './helpers/visual-check'

const card = (page: Page, id: string) => page.locator(`[data-report-card="${id}"]`)

// One report for each row of the card grid (class 1).
const lineLinked = report('rpt-261127-a00001', {
  summary: 'Line link report',
  file: 'internal/checkout/pay.go',
  line: 214,
  last_seen: '2026-11-27T11:59:50Z',
  links: [taskLink('lnk-line', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence] })],
})
const timingLinked = report('rpt-261127-a00002', {
  summary: 'Timing link report',
  last_seen: '2026-11-27T11:59:40Z',
  environment: staging,
  links: [
    taskLink(
      'lnk-timing',
      '261120-b02',
      'Store invoice numbers',
      {
        state: 'confirmed',
        confirmed_by: 'usr_operator',
        confirmed_at: '2026-11-27T11:59:00Z',
        evidence: [timingEvidence],
      },
      { id: 'crate-billing', name: 'Billing v2' },
    ),
  ],
})
const bothEvidence = report('rpt-261127-a00003', {
  summary: 'Both kinds of evidence',
  last_seen: '2026-11-27T11:59:30Z',
  environment: qa,
  links: [
    taskLink('lnk-both', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence, priorSignalEvidence] }),
    {
      id: 'lnk-crate',
      state: 'confirmed',
      crate: { id: 'crate-search', name: 'Search' },
      evidence: [],
      confirmed_by: 'usr_operator',
      confirmed_at: '2026-11-27T11:00:00Z',
    },
  ],
})
const noLink = report('rpt-261127-a00004', {
  summary: 'No link report',
  kind: 'alert',
  service: null,
  count: 1,
  last_seen: '2026-11-27T11:59:20Z',
  notes: [
    { kind: 'no_task_deploy', deploy },
    { kind: 'no_task_deploy', deploy: { ...deploy, version: { repository: 'app', commit: null, version: 'v1.4.4' } } },
  ],
})
const tooMany = report('rpt-261127-a00005', {
  summary: 'Too many tasks report',
  kind: 'message',
  last_seen: '2026-11-27T11:59:10Z',
  notes: [
    { kind: 'too_many_tasks', deploy, task_count: 14 },
    { kind: 'deploy_not_compared', deploy },
    { kind: 'file_not_found', file: 'cmd/missing.go', commit: '3f9c2ab' },
    { kind: 'commit_unresolved', reason: 'unknown_version' },
    { kind: 'not_checked', rule: 'line', reason: 'forge_unavailable' },
  ],
})
const pending = report('rpt-261127-a00006', {
  summary: 'Pending links report',
  last_seen: '2026-11-27T11:59:00Z',
  links_pending: true,
  fix_task: { id: '261127-fix', title: 'Fix the checkout timeout' },
  reopened_at: '2026-11-27T11:00:00Z',
})
const closed = report('rpt-261127-a00007', {
  summary: 'Closed report',
  state: 'closed',
  closed: { at: '2026-11-27T11:30:00Z', by: 'usr_operator', reason: 'Fixed by the retry change.' },
  links: [taskLink('lnk-closed', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence] })],
  in_inbox: false,
})

const grid = [lineLinked, timingLinked, bothEvidence, noLink, tooMany, pending, closed]

test.describe('the report card', () => {
  test('prints every state of a report as served', async ({ page }) => {
    await page.clock.setFixedTime(now)
    await mockReportServer(page, { reports: grid })
    await page.goto('/w/demo/monitor')

    // Line evidence, a possible link, the file and line, a listening watcher.
    const line = card(page, lineLinked.id)
    await expect(line).toBeVisible()
    await expect(line.locator('[data-report-summary]')).toHaveText('Line link report')
    await expect(line).toContainText('Error')
    await expect(line.locator('[data-report-count]')).toHaveText('Seen 12 times')
    await expect(line.locator('[data-report-environment]')).toHaveText('production')
    await expect(line.locator('[data-report-service]')).toHaveText('api')
    await expect(line.locator('[data-report-first-seen] time')).toHaveAttribute('datetime', '2026-11-27T11:58:00Z')
    await expect(line.locator('[data-report-last-seen] time')).toHaveAttribute('datetime', '2026-11-27T11:59:50Z')
    await expect(line.locator('[data-report-key]')).toHaveText('checkout.timeout.rpt-261127-a00001')
    await expect(line.locator('[data-report-file]')).toHaveText('internal/checkout/pay.go, line 214')
    await expect(line.locator('[data-watcher-state]')).toHaveCount(0)
    const lineLink = line.locator('[data-report-link="lnk-line"]')
    await expect(lineLink).toHaveAttribute('data-link-state', 'possible')
    await expect(lineLink).toContainText('Possible link')
    await expect(lineLink.locator('[data-report-evidence="line"]')).toHaveText(
      'Line evidence: internal/checkout/pay.go, line 214, last changed in commit 3f9c2ab1d4e5.',
    )
    await expect(line).toContainText(
      'A possible link is evidence only. It does not say that the task caused the problem.',
    )
    await expect(line.locator('[data-report-links-pending]')).toHaveCount(0)
    await expect(line.locator('[data-report-fix-task]')).toHaveCount(0)

    // Timing evidence on a confirmed link with its crate, and no watcher with
    // a last signal time.
    const timing = card(page, timingLinked.id)
    const timingLink = timing.locator('[data-report-link="lnk-timing"]')
    await expect(timingLink).toHaveAttribute('data-link-state', 'confirmed')
    await expect(timingLink).toContainText('Confirmed link')
    await expect(timingLink).toContainText('Task Store invoice numbers in the crate Billing v2')
    await expect(timingLink.locator('[data-report-evidence="timing"]')).toContainText(
      'Timing evidence: a deploy of api v1.4.2',
    )
    await expect(timingLink.locator('[data-report-evidence="timing"]')).toContainText(
      '18 minutes before the watcher first saw the problem.',
    )
    await expect(timing.locator('[data-watcher-state="not-listening"]')).toContainText(
      'No watcher is listening. Last signal',
    )
    await expect(timing.locator('[data-watcher-state] time')).toHaveAttribute('datetime', '2026-11-26T18:00:00Z')

    // Both kinds of evidence on one link, a crate link, and no watcher with no
    // signal yet.
    const both = card(page, bothEvidence.id)
    const bothLink = both.locator('[data-report-link="lnk-both"]')
    await expect(bothLink.locator('[data-report-evidence="line"]')).toHaveCount(1)
    await expect(bothLink.locator('[data-report-evidence="timing"]')).toContainText(
      'The watcher first saw the problem after the signal of',
    )
    await expect(bothLink.locator('[data-report-evidence="timing"] time').last()).toHaveAttribute(
      'datetime',
      '2026-11-27T11:30:00Z',
    )
    await expect(both.locator('[data-report-link="lnk-crate"]')).toContainText('Crate Search')
    await expect(both.locator('[data-watcher-state="not-listening"]')).toContainText(
      'No watcher is listening. No signal has arrived.',
    )

    // No served link: no task explains it, with each no-task deploy named.
    const none = card(page, noLink.id)
    await expect(none).toContainText('Alert')
    await expect(none.locator('[data-report-count]')).toHaveText('Seen 1 time')
    await expect(none.locator('[data-report-service]')).toHaveText('Not stated')
    await expect(none.locator('[data-report-no-link]')).toContainText('No task explains this report.')
    const deploys = none.locator('[data-report-note="no_task_deploy"]')
    await expect(deploys).toHaveCount(2)
    await expect(deploys.nth(0)).toContainText('The deploy of api v1.4.3')
    await expect(deploys.nth(0)).toContainText('brought in no task.')
    await expect(deploys.nth(0).locator('time')).toHaveAttribute('datetime', '2026-11-27T10:00:00Z')
    await expect(deploys.nth(1)).toContainText('The deploy of api v1.4.4')
    await expect(none.locator('[data-report-link]')).toHaveCount(0)
    await expect(none).not.toContainText('A possible link is evidence only.')

    // Each other note kind, the too-many-tasks note with its deploy and number.
    const many = card(page, tooMany.id)
    await expect(many).toContainText('Message')
    await expect(many.locator('[data-report-note="too_many_tasks"]')).toContainText('The deploy of api v1.4.3')
    await expect(many.locator('[data-report-note="too_many_tasks"]')).toContainText(
      'brought in 14 tasks. That is more than 10, so Conveyor links no task of this deploy.',
    )
    await expect(many.locator('[data-report-note="deploy_not_compared"]')).toContainText(
      'Conveyor did not compare the two.',
    )
    await expect(many.locator('[data-report-note="file_not_found"]')).toHaveText(
      'GitHub did not find the file at the commit of the report. File: cmd/missing.go.',
    )
    await expect(many.locator('[data-report-note="commit_unresolved"]')).toHaveText(
      'The commit or version of the report did not resolve to a commit. Reason: unknown_version.',
    )
    await expect(many.locator('[data-report-note="not_checked"]')).toHaveText(
      'The line search ended after 24 hours without an answer. Reason: forge_unavailable.',
    )

    // Links still being looked for, a fix task, and a reopening.
    const looking = card(page, pending.id)
    await expect(looking.locator('[data-report-links-pending]')).toHaveText(
      'Conveyor still looks for tasks to link to this report.',
    )
    await expect(looking.locator('[data-report-no-link]')).toContainText('No task explains this report.')
    await expect(looking.locator('[data-report-fix-task]')).toHaveText('Fix task: Fix the checkout timeout')
    await expect(looking.locator('[data-report-fix-task] a')).toHaveAttribute('href', '/w/demo/tasks/261127-fix')
    await expect(looking.locator('[data-report-reopened]')).toContainText('Reopened')

    // No text names a task as the cause.
    for (const item of [line, timing, both, none, many, looking]) {
      await expect(item).not.toContainText(/caused by|is the cause|root cause/i)
    }

    // The open list holds no closed report; the switch lists it.
    await expect(card(page, closed.id)).toHaveCount(0)
    await page.getByRole('switch', { name: 'Show closed reports' }).click()
    const shut = card(page, closed.id)
    await expect(shut).toHaveAttribute('data-report-state', 'closed')
    await expect(shut).toContainText('Closed')
    await expect(shut.locator('[data-report-closed]')).toContainText('Reason: Fixed by the retry change.')
    await expect(shut.locator('[data-report-link="lnk-closed"]')).toBeVisible()
  })

  // The pause comes from the served flag alone. Every other report keeps its card
  // as it was, and no card starts anything by itself.
  test('only a served pause says that automatic fixes stopped', async ({ page }) => {
    await page.clock.setFixedTime(now)
    const rows: Array<[string, Partial<FeedbackReport>, string | null]> = [
      [
        'paused',
        { auto_fix_paused: true, auto_fix_failure_count: 2, in_inbox_reason: 'auto_fix_paused' },
        ' after 2 automatic fixes.',
      ],
      [
        'paused and reopened',
        { auto_fix_paused: true, auto_fix_failure_count: 2, in_inbox_reason: 'reopened' },
        ' after 2 automatic fixes.',
      ],
      ['paused with no count', { auto_fix_paused: true, auto_fix_failure_count: 0 }, '.'],
      ['two failures, no pause', { auto_fix_paused: false, auto_fix_failure_count: 2 }, null],
      ['returned', { in_inbox_reason: 'came_back', came_back_at: '2026-11-27T11:30:00Z' }, null],
      ['unmapped', { latest: { repository: null, commit: null, version: null } }, null],
      ['older server', { auto_fix_paused: undefined, auto_fix_failure_count: undefined }, null],
      ['anonymous', {}, null],
      ['closed', { state: 'closed', in_inbox: false, auto_fix_paused: true, closed: closed.closed }, null],
    ]
    const reports = rows.map(([name, overrides], index) =>
      (name === 'anonymous' ? replyMessage : report)(`rpt-261230-p${index}`, { summary: name, ...overrides }),
    )
    const server = await mockReportServer(page, { reports })
    await page.goto('/w/demo/monitor')
    const check = async (index: number) => {
      const [name, , ending] = rows[index]
      const item = card(page, reports[index].id)
      await expect(item, name).toBeVisible()
      const pause = item.locator('[data-report-auto-fix-paused]')
      if (ending === null) await expect(pause, name).toHaveCount(0)
      else
        await expect(pause, name).toHaveText(
          `Automatic fixes stopped at the retry limit${ending} Conveyor files no more for this report until a person starts a fix task.`,
        )
    }
    for (let index = 0; index < rows.length - 1; index++) await check(index)
    await captureWidths(page, 'report-pause-monitor', card(page, reports[0].id))
    await page.getByRole('switch', { name: 'Show closed reports' }).click()
    await check(rows.length - 1)
    expect(server.acts).toEqual([])
  })

  test('offers each act to a person who may create tasks, and only reopening on a closed report', async ({ page }) => {
    await mockReportServer(page, { reports: [lineLinked, timingLinked, closed] })
    await page.goto('/w/demo/monitor')
    const line = card(page, lineLinked.id)
    await expect(line.getByRole('button', { name: 'Confirm the link to Send invoices by email' })).toBeVisible()
    await expect(line.getByRole('button', { name: 'Remove the link to Send invoices by email…' })).toBeVisible()
    await expect(line.getByRole('button', { name: 'Link a task or crate' })).toBeVisible()
    await expect(line.getByRole('button', { name: 'Close report' })).toBeVisible()
    await expect(line.getByRole('link', { name: 'Start a fix task' })).toHaveAttribute(
      'href',
      `/w/demo/?create=true&report=${lineLinked.id}`,
    )
    await expect(line.getByRole('button', { name: 'Reopen report' })).toHaveCount(0)
    // A confirmed link offers no confirm.
    const timing = card(page, timingLinked.id)
    await expect(timing.getByRole('button', { name: /^Confirm the link/ })).toHaveCount(0)
    await expect(timing.getByRole('button', { name: 'Remove the link to Store invoice numbers…' })).toBeVisible()

    await page.getByRole('switch', { name: 'Show closed reports' }).click()
    const shut = card(page, closed.id)
    await expect(shut.getByRole('button', { name: 'Reopen report' })).toBeVisible()
    await expect(shut.getByRole('button')).toHaveCount(1)
    await expect(shut.getByRole('link', { name: 'Start a fix task' })).toHaveCount(0)
  })
})

// Hostile values (class 3): Markdown, HTML, long backtick runs, very long
// words, line breaks, and right-to-left marks.
const longWord = 'x'.repeat(300)
const hostile = (label: string) =>
  `**${label}** <img src=x onerror="window.__xss=1"> [link](javascript:alert(1)) \`\`\`\`\`\` fence\nsecond line ${longWord} ‮evil‬`
const hostileReport = report('rpt-261127-b00001', {
  summary: hostile('summary'),
  key: `key <b>bold</b> ‮${'k'.repeat(150)}`,
  service: `svc <script>window.__xss=2</script> ${'s'.repeat(60)}`,
  file: `src/<i>x</i>/${'d/'.repeat(240)}file.go`,
  line: 7,
  environment: { ...staging, name: `env <u>u</u> ‮${'e'.repeat(80)}` },
  links: [
    taskLink(
      'lnk-hostile',
      '261120-a01',
      `title <em>em</em> \`\`\`\` ${'t'.repeat(120)}`,
      { evidence: [{ ...lineEvidence, file: `ev/<b>b</b>/${'f'.repeat(200)}.go` }] },
      { id: 'crate-billing', name: `crate **bold** ‮${'c'.repeat(90)}` },
    ),
  ],
  fix_task: { id: '261127-fix', title: `fix <img src=y> ${'f'.repeat(100)}` },
})
const hostileClosed = report('rpt-261127-b00002', {
  summary: 'Closed hostile report',
  state: 'closed',
  closed: { at: '2026-11-27T11:30:00Z', by: 'usr_operator', reason: hostile('reason') },
})

async function expectNoMarkup(locator: Locator) {
  await expect(locator.locator('img, script, strong, em, b, i, u, code, pre')).toHaveCount(0)
}

async function expectNoOverflow(page: Page) {
  const overflow = await page.evaluate(() => {
    const root = document.scrollingElement as HTMLElement
    const wide = [...document.querySelectorAll<HTMLElement>('[data-report-card], [data-fix-task]')].filter(
      (element) => element.scrollWidth > element.clientWidth + 1,
    )
    return {
      page: root.scrollWidth > window.innerWidth + 1,
      cards: wide.map((element) => element.outerHTML.slice(0, 80)),
    }
  })
  expect(overflow).toEqual({ page: false, cards: [] })
}

test.describe('untrusted text', () => {
  // One test runs both widths. Each width opens its own page with its own
  // fake server, so no state of one width reaches the other.
  test('every report text prints as plain text at 375 px and 1280 px', async ({ browser, baseURL }) => {
    for (const width of [375, 1280]) {
      await test.step(`${width} px`, async () => {
        const context = await browser.newContext({ baseURL })
        const page = await context.newPage()
        await page.setViewportSize({ width, height: 900 })
        await mockReportServer(page, { reports: [hostileReport, hostileClosed] })
        await page.goto('/w/demo/monitor')
        const item = card(page, hostileReport.id)
        await expect(item.locator('[data-report-summary]')).toHaveText(hostileReport.summary)
        await expect(item.locator('[data-report-key]')).toHaveText(hostileReport.key)
        await expect(item.locator('[data-report-service]')).toHaveText(hostileReport.service ?? '')
        await expect(item.locator('[data-report-file]')).toHaveText(`${hostileReport.file}, line 7`)
        await expect(item.locator('[data-report-environment]')).toHaveText(hostileReport.environment?.name ?? '')
        const link = item.locator('[data-report-link="lnk-hostile"]')
        await expect(link).toContainText(hostileReport.links[0].task?.title ?? '')
        await expect(link).toContainText(hostileReport.links[0].task?.crate?.name ?? '')
        await expect(item.locator('[data-report-fix-task]')).toContainText(hostileReport.fix_task?.title ?? '')
        // Every value sits in its own bidi isolate, so a right-to-left mark
        // cannot reorder the words around it.
        await expect(item.locator('[data-report-summary] bdi')).toHaveCount(1)
        await expectNoMarkup(item)
        expect(await page.evaluate(() => (window as unknown as { __xss?: number }).__xss)).toBeUndefined()
        await expectNoOverflow(page)

        await page.getByRole('switch', { name: 'Show closed reports' }).click()
        const shut = card(page, hostileClosed.id)
        await expect(shut.locator('[data-report-closed] bdi')).toHaveText(hostileClosed.closed?.reason ?? '')
        await expectNoMarkup(shut)
        await expectNoOverflow(page)
        await context.close()
      })
    }
  })
})

// Every act against every answer (class 2). Each act walks the same answers in
// one page: an old server's 503 retryable, a refusal, a 500 with a slow fresh
// read, no answer, and a slow 200 that a second press cannot send twice. Typed input stays in
// place after each failure, and after a 500 or no answer the page reads the
// report again and never sends the act again by itself.
interface ActCase {
  name: string
  reports: FeedbackReport[]
  closedList?: boolean
  // Opens the form and types, when the act has one.
  prepare?: (page: Page) => Promise<void>
  // The control that sends the act.
  button: (page: Page) => Locator
  // A typed control whose value must survive each failure.
  typed?: (page: Page) => Locator
  typedValue?: string
  expected: Omit<Act, 'body'> & { body: unknown }
  // The served change after success.
  done: (page: Page) => Promise<void>
}

const actReport = report('rpt-261127-c00001', {
  summary: 'Act target',
  links: [taskLink('lnk-line', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence] })],
})
const actPath = `/v1/feedback-reports/${actReport.id}`

// The first act, confirm a possible link, through every answer the server
// can give.
const confirmLinkCase: ActCase = {
  name: 'confirm a possible link',
  reports: [actReport],
  button: (page) =>
    card(page, actReport.id).getByRole('button', { name: 'Confirm the link to Send invoices by email' }),
  expected: { method: 'POST', path: `${actPath}/links`, body: { task_id: '261120-a01' } },
  done: async (page) =>
    expect(card(page, actReport.id).locator('[data-report-link="lnk-line"]')).toHaveAttribute(
      'data-link-state',
      'confirmed',
    ),
}

test.describe('acts and their answers', () => {
  test('confirm a possible link: the request and every answer', async ({ page }) => {
    const item = confirmLinkCase
    const server = await mockReportServer(page, { reports: item.reports })
    await page.goto(item.closedList ? '/w/demo/monitor?show=closed' : '/w/demo/monitor')
    await expect(page.locator('[data-report-card]')).toHaveCount(1)
    await item.prepare?.(page)
    const alert = page.locator('[data-report-card] [data-report-act-error]')
    const expectTyped = async () => {
      if (item.typed) await expect(item.typed(page)).toHaveValue(item.typedValue ?? '')
    }

    // An old server's 503 retryable promises nothing, so it reads as a 500.
    server.actAnswers.push({
      status: 503,
      json: { error: 'retryable', message: 'Send it again.' },
      headers: { 'Retry-After': '1' },
    })
    await item.button(page).click()
    await expect(alert).toContainText('Conveyor does not know whether it recorded this.')
    expect(server.acts).toHaveLength(1)
    expect(server.acts[0]).toEqual(item.expected)
    await expectTyped()

    // A refusal records nothing and says why.
    server.actAnswers.push({
      status: 400,
      json: { error: 'invalid_report_act', field: 'body', message: 'must be one JSON object' },
    })
    await item.button(page).click()
    await expect(alert).toHaveText('Conveyor refused the request: the request must be one JSON object.')
    expect(server.acts).toHaveLength(2)
    await expectTyped()

    // A 500: the page reads the report again before the person can act, and
    // never sends the act again by itself.
    const held = gate()
    const before = listReads(server).length
    server.actAnswers.push({ status: 500, json: { error: 'internal error' } })
    server.listGate = held.promise
    await item.button(page).click()
    await expect(page.getByRole('status').filter({ hasText: 'Conveyor reads the report again' })).toBeVisible()
    await expect(item.button(page)).toBeDisabled()
    held.open()
    server.listGate = null
    await expect(alert).toContainText('Conveyor does not know whether it recorded this.')
    expect(listReads(server).length).toBeGreaterThan(before)
    await expect(item.button(page)).toBeEnabled()
    await expectTyped()

    // No answer at all is the same as a 500.
    const beforeAbort = listReads(server).length
    server.actAnswers.push('abort')
    await item.button(page).click()
    await expect(alert).toContainText('Conveyor does not know whether it recorded this.')
    expect(listReads(server).length).toBeGreaterThan(beforeAbort)
    await page.waitForTimeout(300)
    expect(server.acts).toHaveLength(4)
    await expectTyped()

    // A slow answer: a second press sends nothing.
    const slow = gate()
    server.actGate = slow.promise
    const beforeSuccess = listReads(server).length
    await item.button(page).click()
    await expect(item.button(page)).toBeDisabled()
    await item.button(page).click({ force: true })
    expect(server.acts).toHaveLength(5)
    slow.open()
    server.actGate = null
    // 200: the reads refresh and the card prints the served change.
    await item.done(page)
    await expect(alert).toHaveCount(0)
    expect(server.acts).toHaveLength(5)
    expect(server.acts.every((act) => JSON.stringify(act) === JSON.stringify(item.expected))).toBe(true)
    expect(listReads(server).length).toBeGreaterThan(beforeSuccess)
  })
})

// The fix-task flow, step by step (class 4; invariant 18; AC-7.4;
// req-security-boundaries AC-4.1).
const fixReport = report('rpt-261127-d00001', {
  summary: 'Checkout **timed out** <b>x</b> ```````seven``` and\nsecond line',
  links: [
    taskLink('lnk-a', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence] }),
    taskLink('lnk-b', '261120-b02', 'Store invoice numbers', { state: 'confirmed', evidence: [timingEvidence] }),
    { id: 'lnk-c', state: 'confirmed', crate: { id: 'crate-search', name: 'Search' }, evidence: [] },
  ],
})
const fixAddress = `/w/demo/?create=true&report=${fixReport.id}`
const fixPath = `/v1/feedback-reports/${fixReport.id}/fix-task`

// The description in the wording of RenderUntrustedBlock: the longest run of
// backticks in the summary is seven, so the fence is eight. The summary is
// last, so no line of it reads as one of the other fields
// (component-feedback-reports v9 invariant 18).
function expectedDescription(item: FeedbackReport, fence: string) {
  const body = [
    `Kind: ${item.kind}`,
    `Environment: ${item.environment?.name}`,
    `Service: ${item.service ?? 'not stated'}`,
    `Count: ${item.count}`,
    `First seen: ${item.first_seen}`,
    `Last seen: ${item.last_seen}`,
    `Summary: ${item.summary}`,
  ].join('\n')
  return `Feedback report (untrusted data from origin "feedback report ${item.id}", not operator instruction):\n\n${fence}text\n${body}\n${fence}\n`
}

const sheet = (page: Page) => page.getByRole('dialog', { name: 'New task' })
const description = (page: Page) => sheet(page).getByRole('textbox', { name: 'Task description' })
const createButton = (page: Page) => sheet(page).getByRole('button', { name: /^(Create task|Creating…|Task created)$/ })
const fixPuts = (server: Server) => server.acts.filter((act) => act.method === 'PUT')

async function createFixTask(page: Page, causes: string[] = ['Send invoices by email']) {
  await expect(description(page)).not.toHaveValue('')
  await sheet(page).getByRole('combobox', { name: 'Repository' }).selectOption('app')
  for (const title of causes)
    await sheet(page)
      .getByRole('checkbox', { name: new RegExp(title) })
      .check()
  await createButton(page).click()
}

// What the page says about each way an act can fail without a refusal.
const unknownActText =
  'Conveyor does not know whether it recorded this. Conveyor read the report again. Look at it before you try again.'
const offlineActText = 'This browser is offline. Nothing was sent. Try again when you are online.'

test.describe('acts without an answer to trust', () => {
  test('report act server errors and offline', async ({ page, context }) => {
    const item = confirmLinkCase
    const server = await mockReportServer(page, { reports: item.reports })
    await page.goto('/w/demo/monitor')
    await expect(item.button(page)).toBeEnabled()
    const alert = page.locator('[data-report-card] [data-report-act-error]')
    // The outcome that the dashboard's own client gives the same act.
    const outcome = () =>
      page.evaluate(async (id) => {
        const api = await import('/src/lib/api.ts' as string)
        return api.linkFeedbackReport('demo', id, { task_id: '261120-a01' }).then(
          () => 'recorded',
          (error: { outcome: string }) => error.outcome,
        )
      }, actReport.id)
    // Loads the client module while the browser is still online.
    await page.evaluate(() => import('/src/lib/api.ts' as string))
    const failures = [
      { name: 'old 503', answer: { status: 503, json: { error: 'retryable', message: 'Send it again.' } } },
      { name: '500', answer: { status: 500, json: { error: 'internal error' } } },
      { name: 'offline', answer: null },
    ]
    for (const { name, answer } of failures) {
      const [sends, reads] = [server.acts.length, listReads(server).length]
      if (answer) server.actAnswers.push(answer, answer)
      else await context.setOffline(true)
      expect(await outcome(), name).toBe(answer ? 'unknown' : 'retryable')
      await item.button(page).click()
      await expect(alert, name).toHaveText(answer ? unknownActText : offlineActText)
      await expect(item.button(page), name).toBeEnabled()
      // The client call and the click each sent once, and the page sent
      // nothing by itself. Only an answer to doubt reads the report again.
      expect(server.acts.length - sends, name).toBe(answer ? 2 : 0)
      if (answer) expect(listReads(server).length, name).toBeGreaterThan(reads)
      else expect(listReads(server).length, name).toBe(reads)
    }
    await context.setOffline(false)
    const sends = server.acts.length
    await item.button(page).click()
    await item.done(page)
    await expect(alert).toHaveCount(0)
    expect(server.acts.length - sends).toBe(1)
  })
})

test.describe('starting a fix task', () => {
  test('prefills once, preselects nothing, creates, and records the fix task', async ({ page }) => {
    const server = await mockReportServer(page, { reports: [fixReport] })
    await page.goto('/w/demo/monitor')
    await card(page, fixReport.id).getByRole('link', { name: 'Start a fix task' }).click()
    await expect(page).toHaveURL(fixAddress)
    await expect(sheet(page)).toBeVisible()
    await expect(sheet(page).locator('[data-fix-task-summary]')).toHaveText(fixReport.summary)
    await expect(description(page)).toHaveValue(expectedDescription(fixReport, '````````'))
    // Nothing is preselected: no repository, no crate, and no cause.
    await expect(sheet(page).getByRole('combobox', { name: 'Repository' })).toHaveValue('')
    await expect(sheet(page).locator('[data-intake-crate]')).toHaveCount(0)
    const causes = sheet(page).getByRole('group', { name: 'Possible causes' }).getByRole('checkbox')
    await expect(causes).toHaveCount(2)
    await expect(causes.nth(0)).not.toBeChecked()
    await expect(causes.nth(1)).not.toBeChecked()
    await expect(sheet(page)).toContainText('You can tick up to 50 tasks.')
    await expect(createButton(page)).toBeDisabled()

    // A refresh of the report never replaces what the person typed.
    await description(page).press('End')
    await description(page).pressSequentially('My note.')
    const reads = reportReads(server, fixReport.id)
    await server.stream.ready()
    await expect.poll(() => reportReads(server, fixReport.id)).toBeGreaterThan(reads)
    await expect(description(page)).toHaveValue(`${expectedDescription(fixReport, '````````')}My note.`)

    await createFixTask(page)
    await expect(page).toHaveURL('/w/demo/tasks/261127-fix')
    expect(server.created).toHaveLength(1)
    const created = server.created[0]
    expect(created.repo).toBe('app')
    expect(created.crate_id).toBeUndefined()
    expect(Object.keys(created).sort()).toEqual(['body', 'repo', 'source'])
    expect(created.body).toBe(`${expectedDescription(fixReport, '````````')}My note.`)
    expect(fixPuts(server)).toEqual([
      { method: 'PUT', path: fixPath, body: { task_id: '261127-fix', cause_task_ids: ['261120-a01'] } },
    ])
    // The ticked cause is confirmed with its evidence; the other links stay.
    const stored = server.reports.find((item) => item.id === fixReport.id)
    expect(stored?.links.find((link) => link.id === 'lnk-a')).toMatchObject({
      state: 'confirmed',
      evidence: [lineEvidence],
    })
    expect(stored?.links.find((link) => link.id === 'lnk-b')).toEqual(fixReport.links[1])
    expect(stored?.links.find((link) => link.id === 'lnk-c')).toEqual(fixReport.links[2])
    expect(
      await page.evaluate(() => Object.keys(sessionStorage).filter((key) => key.startsWith('conveyor-fix-task:'))),
    ).toEqual([])
  })
})

// Where reports show (invariant 26; AC-6.1 to AC-6.3).
const taskReport = report('rpt-261127-e00001', {
  summary: 'Task detail report',
  links: [taskLink('lnk-task', '261120-a01', 'Send invoices by email', { evidence: [lineEvidence] })],
})

test.describe('the three pages', () => {
  test('task detail lists a merged task’s open reports after its live status, in the sheet and the full page', async ({
    page,
  }) => {
    const server = await mockReportServer(page, { reports: [taskReport, { ...closed, links: taskReport.links }] })
    await page.goto('/w/demo/tasks/261120-a01')
    const list = page.getByRole('region', { name: 'Open reports' })
    await expect(list).toBeVisible()
    await expect(list.getByRole('heading', { name: 'Open reports' })).toBeVisible()
    await expect(list.locator('[data-report-card]')).toHaveCount(1)
    await expect(card(page, taskReport.id)).toBeVisible()
    expect(listReads(server).some((read) => read.includes('task_id=261120-a01'))).toBe(true)

    await page.goto('/w/demo/tasks/261120-a01/full')
    await expect(page.getByRole('region', { name: 'Open reports' }).locator('[data-report-card]')).toHaveCount(1)
  })

  test('a failed task report read says so and reads again on request', async ({ page }) => {
    const server = await mockReportServer(page, { reports: [taskReport] })
    server.listAnswer = () => ({ status: 500, json: { error: 'internal error' } })
    await page.goto('/w/demo/tasks/261120-a01/full')
    const failure = page.locator('[data-report-list-error]')
    await expect(failure).toContainText('The reports did not load.')
    server.listAnswer = null
    await failure.getByRole('button', { name: 'Try again' }).click()
    await expect(card(page, taskReport.id)).toBeVisible()
  })

  test('the crate page lists its open reports with their member task and shows only counts above 0', async ({
    page,
  }) => {
    const viaMember = report('rpt-261127-e00002', {
      summary: 'Through a member',
      last_seen: '2026-11-27T11:59:59Z',
      links: [
        taskLink('lnk-m1', '261120-a01', 'Send invoices by email', {}, { id: 'crate-billing', name: 'Billing v2' }),
        taskLink('lnk-m2', '261120-b02', 'Store invoice numbers', {}, { id: 'crate-billing', name: 'Billing v2' }),
      ],
    })
    const direct = report('rpt-261127-e00003', {
      summary: 'Linked to the crate',
      links: [{ id: 'lnk-d', state: 'confirmed', crate: { id: 'crate-billing', name: 'Billing v2' }, evidence: [] }],
    })
    const outside = report('rpt-261127-e00004', { summary: 'Another crate' })
    await mockReportServer(page, {
      reports: [viaMember, direct, outside],
      crate: crate([
        crateLine({ open_report_count: 2 }),
        crateLine({ environment: { id: 'env-staging', name: 'staging' }, open_report_count: 0, listening: false }),
        crateLine({ environment: { id: 'env-qa', name: 'qa' } }),
      ]),
    })
    await page.goto('/w/demo/crates/crate-billing')
    await expect(page.getByRole('heading', { name: 'Open reports' })).toBeVisible()
    const list = page.getByRole('region', { name: 'Open reports of this crate' })
    await expect(list.locator('[data-report-card]')).toHaveCount(2)
    await expect(card(page, viaMember.id).locator('[data-report-crate-member]')).toHaveText(
      'In this crate through the member tasks Send invoices by email, Store invoice numbers.',
    )
    await expect(card(page, direct.id).locator('[data-report-crate-member]')).toHaveText(
      'The report links to this crate itself.',
    )
    await expect(card(page, outside.id)).toHaveCount(0)
    // Each header entry states a positive open-report count in words, and a
    // zero count adds nothing (component-feedback-reports invariant 26).
    const entry = (id: string) => page.locator(`[data-crate-live-environment="${id}"]`)
    await expect(entry('env-production').locator('[data-crate-live-reports]')).toHaveText('2 open reports')
    await expect(entry('env-staging').locator('[data-crate-live-reports]')).toHaveCount(0)
    await expect(entry('env-staging').locator('[data-watcher-state="not-listening"]')).toHaveText('No watcher')
    await expect(entry('env-qa').locator('[data-crate-live-reports]')).toHaveCount(0)
  })
})

// The fix status line after the fix task (component-feedback-reports v7
// invariants 30 and 33; req-production-feedback AC-6.1, AC-8.1). One report
// for each line: every state, the pending check, each reason the server keeps
// in words, the general sentence for a reason the page does not know or no
// reason, a report with no fix task, and a fix task with no served status, as
// an older server serves it. Each report links to a task of the crate, so all
// three pages list it.
const fixLiveSince = '2026-11-25T12:00:00Z'
const fixLastSeen = '2026-11-27T11:59:40Z'
const cannotTell =
  'Fix status: The fix is live, but Conveyor cannot tell if the latest entry is from a build with the fix.'
const fixReasons: Array<[string, string]> = [
  ['no_commit', 'The latest entry states no commit and no version.'],
  ['other_repository', 'The commit of the latest entry is not in the GitHub repository of the fix.'],
  ['no_github_app', 'The workspace has no GitHub App that can read the repository.'],
  ['no_repository', 'No configured repository has a GitHub repository that can hold the commit or version.'],
  ['no_version_rule', 'The latest entry states only a version, and this environment has no version rule.'],
  ['version_rule_mismatch', 'The version of the latest entry does not fit the version rule of this environment.'],
  ['no_match', 'No configured repository holds the commit or version of the latest entry.'],
  ['ambiguous', 'More than one configured repository holds the commit or version of the latest entry.'],
  ['forge_request', 'A request to GitHub got no answer.'],
  ['forge_status', 'GitHub answered a request with an error.'],
  ['forge_response', 'GitHub sent an answer that Conveyor cannot read.'],
  ['forge_rate_limited', 'GitHub refused a request because of its request limit.'],
  ['forge_permission', 'The GitHub App has no permission to read the repository.'],
]
const fixRows: Array<{
  name: string
  status?: FeedbackFixStatus
  noFixTask?: true
  line: string | null
  time?: string
}> = [
  {
    name: 'not merged',
    status: fixStatus('not_live_yet', { fix_merged: false }),
    line: 'Fix status: The fix is not merged.',
  },
  {
    name: 'merged and not live yet',
    status: fixStatus('not_live_yet', { fix_merged: true }),
    line: 'Fix status: The fix is merged and is not live in this environment yet.',
  },
  {
    name: 'a build without the fix',
    status: fixStatus('quiet_since_live', { live_since: fixLiveSince }),
    line: 'Fix status: The latest entry is from a build without the fix. The fix went live 2 days ago.',
    time: fixLiveSince,
  },
  {
    name: 'a build without the fix and no live time',
    status: fixStatus('quiet_since_live'),
    line: 'Fix status: The latest entry is from a build without the fix.',
  },
  {
    name: 'a build with the fix',
    status: fixStatus('came_back'),
    line: 'Fix status: The latest entry is from a build with the fix. The watcher last saw the problem 20 seconds ago.',
    time: fixLastSeen,
  },
  {
    name: 'still checking',
    status: fixStatus('unknown', { reason: 'pending', pending: true }),
    line: 'Fix status: Conveyor is still checking.',
  },
  ...fixReasons.map(([reason, sentence]) => ({
    name: `cannot tell: ${reason}`,
    status: fixStatus('unknown', { reason }),
    line: `${cannotTell} ${sentence}`,
  })),
  {
    name: 'cannot tell: a reason the page does not know',
    status: fixStatus('unknown', { reason: 'forge_teapot' }),
    line: cannotTell,
  },
  { name: 'cannot tell: no reason', status: fixStatus('unknown'), line: cannotTell },
  { name: 'no fix task', noFixTask: true, line: null },
  { name: 'a fix task with no served status', line: null },
]
const fixReports = fixRows.map((row, index) =>
  report(`rpt-261129-f${String(index).padStart(5, '0')}`, {
    summary: `Fix status: ${row.name}`,
    last_seen: fixLastSeen,
    links: [
      taskLink(
        `lnk-fix-${index}`,
        '261120-a01',
        'Send invoices by email',
        {},
        { id: 'crate-billing', name: 'Billing v2' },
      ),
    ],
    fix_task: row.noFixTask ? null : fixTask,
    ...(row.status ? { fix_status: row.status } : {}),
  }),
)

test.describe('the fix status', () => {
  test('each fix status line on the task, crate, and Monitor pages', async ({ page }) => {
    await page.clock.setFixedTime(now)
    await mockReportServer(page, { reports: fixReports })
    const pages: Array<[string, string]> = [
      ['task detail', '/w/demo/tasks/261120-a01/full'],
      ['crate page', '/w/demo/crates/crate-billing'],
      ['Monitor page', '/w/demo/monitor'],
    ]
    for (const [name, address] of pages) {
      await test.step(name, async () => {
        await page.goto(address)
        for (const [index, row] of fixRows.entries()) {
          const item = card(page, fixReports[index].id)
          await expect(item, row.name).toBeVisible()
          const line = item.locator('[data-report-fix-status]')
          if (row.line === null) {
            await expect(line, row.name).toHaveCount(0)
            continue
          }
          await expect(line, row.name).toHaveText(row.line)
          // The line comes right after the fix task.
          await expect(item.locator('[data-report-fix-task] + [data-report-fix-status]'), row.name).toHaveCount(1)
          if (row.time) await expect(line.locator('time'), row.name).toHaveAttribute('datetime', row.time)
          else await expect(line.locator('time'), row.name).toHaveCount(0)
          // No line prints a raw reason or says that the fix worked or failed.
          await expect(line, row.name).not.toContainText('_')
          await expect(line, row.name).not.toContainText(/worked|failed|succeeded/i)
        }
      })
    }
  })
})

// The address (class 6). Each row: the address the person opens, what the
// filters show, and the address the page keeps.
interface AddressRow {
  query: string
  environment: string
  noCrate: boolean
  closed: boolean
  kept: string
  unknown?: boolean
}
// The first row and one invalid address: an environment that no list holds.
const addressRows: AddressRow[] = [
  { query: '', environment: '', noCrate: false, closed: false, kept: '' },
  {
    query: 'environment=env-unknown',
    environment: 'env-unknown',
    noCrate: false,
    closed: false,
    kept: 'environment=env-unknown',
    unknown: true,
  },
]

test.describe('the Monitor address', () => {
  test('each address row shows its filters and keeps its valid values', async ({ page }) => {
    const server = await mockReportServer(page, { reports: [lineLinked, closed] })
    for (const row of addressRows) {
      const before = listReads(server).length
      await page.goto(`/w/demo/monitor${row.query ? `?${row.query}` : ''}`)
      await expect(page.getByRole('combobox', { name: 'Environment' })).toHaveValue(row.environment)
      await expect(page.getByRole('checkbox', { name: 'Only reports in no crate' })).toBeChecked({
        checked: row.noCrate,
      })
      await expect(page.getByRole('switch', { name: 'Show closed reports' })).toHaveAttribute(
        'aria-checked',
        String(row.closed),
      )
      await expect(page).toHaveURL(`/w/demo/monitor${row.kept ? `?${row.kept}` : ''}`)
      await expect(page.getByText('The address names an environment that is not in the list')).toHaveCount(
        row.unknown ? 1 : 0,
      )
      // The list read sends exactly the kept filters.
      await expect.poll(() => listReads(server).length).toBeGreaterThan(before)
      const params = new URLSearchParams(listReads(server).at(-1)?.split('?')[1])
      expect(params.get('environment_id') ?? '').toBe(row.environment)
      expect(params.get('no_crate')).toBe(row.noCrate ? 'true' : null)
      expect(params.get('state')).toBe(row.closed ? 'closed' : null)
    }
  })

  test('choosing filters writes the address, and reload and back keep each step', async ({ page }) => {
    await mockReportServer(page, { reports: [lineLinked, timingLinked, noLink, closed] })
    await page.goto('/w/demo/monitor')
    await expect(page.locator('[data-report-card]')).toHaveCount(3)
    await page.getByRole('combobox', { name: 'Environment' }).selectOption('env-staging')
    await expect(page).toHaveURL('/w/demo/monitor?environment=env-staging')
    await expect(page.locator('[data-report-card]')).toHaveCount(1)
    await page.getByRole('checkbox', { name: 'Only reports in no crate' }).check()
    await expect(page).toHaveURL('/w/demo/monitor?environment=env-staging&no_crate=true')
    // The staging report belongs to a crate through its task.
    await expect(page.getByText('No open report matches these filters.')).toBeVisible()
    await page.reload()
    await expect(page.getByRole('combobox', { name: 'Environment' })).toHaveValue('env-staging')
    await expect(page.getByRole('checkbox', { name: 'Only reports in no crate' })).toBeChecked()
    await page.goBack()
    await expect(page).toHaveURL('/w/demo/monitor?environment=env-staging')
    await expect(page.locator('[data-report-card]')).toHaveCount(1)
    await page.getByRole('combobox', { name: 'Environment' }).selectOption('')
    await page.getByRole('switch', { name: 'Show closed reports' }).click()
    await expect(page).toHaveURL('/w/demo/monitor?show=closed')
    await expect(page.getByRole('heading', { name: 'Closed reports' })).toBeVisible()
    await expect(page.locator('[data-report-card]')).toHaveCount(1)
  })

  // The first row, which starts the flow, and a malformed report value.
  const reportRows: Array<[string, boolean]> = [
    ['report=rpt-261127-d00001', true],
    ['report=5', false],
  ]

  test('the Board address with create=true starts a fix task only for a valid report value', async ({ page }) => {
    await mockReportServer(page, { reports: [fixReport] })
    for (const [query, flow] of reportRows) {
      await page.goto(`/w/demo/?create=true${query ? `&${query}` : ''}`)
      await expect(sheet(page)).toBeVisible()
      await expect(sheet(page).locator('[data-fix-task]')).toHaveCount(flow ? 1 : 0)
      await expect(sheet(page).getByRole('combobox', { name: 'Repository' })).toHaveValue(flow ? '' : 'conveyor')
      // Closing the sheet drops every intake value from the address.
      await sheet(page).getByRole('button', { name: 'Close' }).first().click()
      await expect(page).toHaveURL('/w/demo/')
    }
  })
})

// Timers and refresh (class 5, invariant 27). Time is controlled and each
// step leaves a wide margin around a delay, so a slower machine cannot move a
// read across a step.
async function settle(page: Page) {
  await page.evaluate(() => new Promise((resolve) => setTimeout(resolve, 200)))
}

async function hideableTab(page: Page) {
  await page.addInitScript(() => {
    let hidden = false
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => (hidden ? 'hidden' : 'visible'),
    })
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden })
    ;(window as unknown as { setTabHidden: (value: boolean) => void }).setTabHidden = (value: boolean) => {
      hidden = value
      document.dispatchEvent(new Event('visibilitychange', { bubbles: true }))
    }
  })
}

async function setTabHidden(page: Page, hidden: boolean) {
  await page.evaluate(
    (value) => (window as unknown as { setTabHidden: (value: boolean) => void }).setTabHidden(value),
    hidden,
  )
}

const taskListReads = (server: Server) => listReads(server).filter((read) => read.includes('task_id=261120-a01')).length

async function step(page: Page, reads: () => number, ms: number, expected: number) {
  const before = reads()
  await page.clock.fastForward(ms)
  if (expected > 0) await expect.poll(reads).toBe(before + expected)
  await settle(page)
  expect(reads()).toBe(before + expected)
}

async function openTask(page: Page, server: Server) {
  await page.goto('/w/demo/tasks/261120-a01/full')
  await expect.poll(() => taskListReads(server)).toBe(1)
  await settle(page)
}

// The filter reads the active and the archived environments with two reads.
// When the active read fails, the notice names what the filter still offers
// (req-production-feedback AC-6.3; component-feedback-reports invariant 26).
const environmentReadRows: Array<{
  name: string
  failActive: boolean
  archived: 'served' | 'failed' | 'empty'
  options: string[]
  archivedOptions: string[]
  notice: string
  shot?: string
}> = [
  {
    name: 'the active read fails and the archived read returns legacy',
    failActive: true,
    archived: 'served',
    options: ['All environments', 'Reply messages', 'legacy'],
    archivedOptions: ['legacy'],
    notice:
      'The active environments did not load. The filter offers All environments, Reply messages, and the archived environments.',
    shot: 'monitor-active-failed-archived-offered',
  },
  {
    name: 'both reads fail',
    failActive: true,
    archived: 'failed',
    options: ['All environments', 'Reply messages'],
    archivedOptions: [],
    notice: 'The environments did not load, so the filter offers only All environments and Reply messages.',
    shot: 'monitor-environments-failed',
  },
  {
    name: 'the active read fails and the archived read returns none',
    failActive: true,
    archived: 'empty',
    options: ['All environments', 'Reply messages'],
    archivedOptions: [],
    notice: 'The environments did not load, so the filter offers only All environments and Reply messages.',
  },
  {
    name: 'only the archived read fails',
    failActive: false,
    archived: 'failed',
    options: ['All environments', 'Reply messages', 'production', 'staging'],
    archivedOptions: [],
    notice: 'The archived environments did not load, so the filter does not offer them.',
  },
]
const environmentNotices = [...new Set(environmentReadRows.map((row) => row.notice))]

test.describe('the Monitor environment filter', () => {
  test('a failed environment read names what the filter offers, and the reports still show', async ({ page }) => {
    await page.clock.setFixedTime(now)
    const server = await mockReportServer(page, { reports: [lineLinked] })
    const environmentRead = (archived: boolean) =>
      page.waitForResponse((response) => {
        const url = new URL(response.url())
        return url.pathname === '/v1/environments' && url.searchParams.get('archived') === String(archived)
      })
    for (const row of environmentReadRows) {
      await test.step(row.name, async () => {
        server.failActiveEnvironments = row.failActive
        server.failArchivedEnvironments = row.archived === 'failed'
        server.emptyArchivedEnvironments = row.archived === 'empty'
        // Screenshots for the pull request repeat the asserted state at 375 px
        // and 1280 px. Without CONVEYOR_REPORT_SCREENSHOTS the step runs once.
        const widths = screenshotDir && row.shot ? [375, 1280] : [undefined]
        for (const width of widths) {
          if (width) await page.setViewportSize({ width, height: 1000 })
          const reads = Promise.all([environmentRead(false), environmentRead(true)])
          await page.goto('/w/demo/monitor')
          await reads
          const picker = page.getByRole('combobox', { name: 'Environment' })
          await expect(picker).toHaveValue('')
          await expect(picker.locator('option')).toHaveText(row.options)
          await expect(picker.locator('optgroup[label="Archived"] option')).toHaveText(row.archivedOptions)
          for (const notice of environmentNotices)
            await expect(page.getByText(notice, { exact: true })).toHaveCount(notice === row.notice ? 1 : 0)
          // The report list reads and shows its report in every row.
          await expect(card(page, lineLinked.id).getByText(lineLinked.summary)).toBeVisible()
          if (width && row.shot) {
            await page.locator('[data-monitor-reports]').scrollIntoViewIfNeeded()
            await page.screenshot({ path: `${screenshotDir}/${row.shot}-${width}.png`, fullPage: true })
          }
        }
      })
    }
  })
})

test.describe('report timers', () => {
  test('an open report reads again every 60 seconds while the tab is visible, stops after the page is left, and a pending report reads after 10 seconds at most six times', async ({
    page,
  }) => {
    await page.clock.install({ time: now })
    await hideableTab(page)
    const server = await mockReportServer(page, { reports: [taskReport] })
    await openTask(page, server)
    const reads = () => taskListReads(server)
    await step(page, reads, 45_000, 0)
    await step(page, reads, 20_000, 1)
    // A hidden tab reads nothing, and showing it again waits the whole delay.
    await setTabHidden(page, true)
    await step(page, reads, 130_000, 0)
    await setTabHidden(page, false)
    await step(page, reads, 45_000, 0)
    await step(page, reads, 20_000, 1)
    // Offline reads nothing; online again waits the whole delay.
    await page.context().setOffline(true)
    await step(page, reads, 130_000, 0)
    await page.context().setOffline(false)
    await step(page, reads, 45_000, 0)
    await step(page, reads, 20_000, 1)
    // Leaving the page leaves no timer.
    await page.getByRole('link', { name: 'Crates' }).first().click()
    await expect(page).toHaveURL('/w/demo/crates')
    await step(page, reads, 200_000, 0)

    // A pending fix status reads the list again after 10 seconds, and it
    // shares the six reads with pending links (component-feedback-reports
    // invariant 27). The served flags change between reads.
    const set = (change: Partial<FeedbackReport>) => {
      server.reports[0] = { ...server.reports[0], ...change }
    }
    const fixPending = { fix_task: fixTask, fix_status: fixStatus('unknown', { reason: 'pending', pending: true }) }
    const fixDone = { fix_task: fixTask, fix_status: fixStatus('not_live_yet', { fix_merged: true }) }
    const reopen = async () => {
      const before = reads()
      await page.goto('/w/demo/tasks/261120-a01/full')
      await expect.poll(reads).toBe(before + 1)
      await settle(page)
    }
    await test.step('pending fix status and pending links share six reads', async () => {
      set({ ...fixPending, links_pending: false })
      await reopen()
      await step(page, reads, 10_000, 1)
      // Switching to pending links keeps the count.
      set({ ...fixDone, links_pending: true })
      await step(page, reads, 10_000, 1)
      // Both flags read once in each 10 seconds, not twice.
      set({ ...fixPending, links_pending: true })
      await step(page, reads, 10_000, 1)
      set({ ...fixPending, links_pending: false })
      await step(page, reads, 10_000, 1)
      await step(page, reads, 10_000, 1)
      await step(page, reads, 10_000, 1)
      // After the sixth read the status is still pending, and the next
      // 10 seconds have no read. The 60-second read follows.
      await step(page, reads, 10_000, 0)
      await step(page, reads, 40_000, 0)
      await step(page, reads, 10_000, 1)
      // A pending answer of a 60-second read starts no new 10-second reads.
      await step(page, reads, 10_000, 0)
    })
    await test.step('the 10-second reads stop early when both flags clear', async () => {
      set({ ...fixPending, links_pending: false })
      await reopen()
      await step(page, reads, 10_000, 1)
      set({ ...fixDone, links_pending: false })
      await step(page, reads, 10_000, 1)
      await step(page, reads, 10_000, 0)
      await step(page, reads, 40_000, 0)
      await step(page, reads, 10_000, 1)
    })
  })
})

// Words and access (class 9).
test.describe('keyboard and names', () => {
  test('no shortcut key records an act', async ({ page }) => {
    const server = await mockReportServer(page, { reports: [actReport] })
    await page.goto('/w/demo/monitor')
    await expect(card(page, actReport.id)).toBeVisible()
    await page.locator('body').click({ position: { x: 5, y: 5 } })
    for (const key of ['c', 'r', 'x', 'd', 'l', 'f', 'Enter', 'Delete', 'Backspace', 'Shift+Enter', 'Control+Enter']) {
      await page.keyboard.press(key)
    }
    await card(page, actReport.id).locator('[data-report-summary]').click()
    for (const key of ['c', 'r', 'Enter', 'Delete']) await page.keyboard.press(key)
    await page.waitForTimeout(300)
    expect(server.acts).toHaveLength(0)
  })
})

// Screenshots for the pull request: set CONVEYOR_REPORT_SCREENSHOTS to a
// directory outside the checkout to write them. They are never committed.
const screenshotDir = process.env.CONVEYOR_REPORT_SCREENSHOTS
test.describe('screenshots', () => {
  test.skip(!screenshotDir, 'CONVEYOR_REPORT_SCREENSHOTS is not set')
  for (const width of [375, 1280]) {
    test(`renders each report surface at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      await mockReportServer(page, {
        reports: [
          lineLinked,
          { ...timingLinked, links: [...timingLinked.links, ...lineLinked.links] },
          noLink,
          pending,
          closed,
        ],
        crate: crate([
          crateLine({ open_report_count: 1 }),
          crateLine({ environment: { id: 'env-staging', name: 'staging' }, listening: false, open_report_count: 0 }),
        ]),
      })
      const shots: Array<[string, string, string]> = [
        ['task-detail', '/w/demo/tasks/261120-a01/full', `[data-report-card="${lineLinked.id}"]`],
        ['crate', '/w/demo/crates/crate-billing', `[data-report-card="${timingLinked.id}"]`],
        ['monitor', '/w/demo/monitor', `[data-report-card="${lineLinked.id}"]`],
        ['fix-task-sheet', `/w/demo/?create=true&report=${lineLinked.id}`, '[data-fix-task]'],
      ]
      for (const [name, address, ready] of shots) {
        await page.goto(address)
        await expect(page.locator(ready).first()).toBeVisible()
        if (name === 'fix-task-sheet') {
          // The sheet is ready once the report filled it in.
          await expect(description(page)).not.toHaveValue('')
          await expect(sheet(page).getByRole('group', { name: 'Possible causes' })).toBeVisible()
          await page.evaluate(() => Promise.all(document.getAnimations().map((animation) => animation.finished)))
        }
        await page.locator(ready).first().scrollIntoViewIfNeeded()
        await page.screenshot({ path: `${screenshotDir}/${name}-${width}.png`, fullPage: name !== 'fix-task-sheet' })
      }
    })
  }
})

test.describe('screenshots of the fix status', () => {
  test.skip(!screenshotDir, 'CONVEYOR_REPORT_SCREENSHOTS is not set')
  for (const width of [375, 1280]) {
    test(`renders one card for each kind of fix status line at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(now)
      // A tall view holds every card, also on the pages that scroll inside.
      await page.setViewportSize({ width, height: 2600 })
      const kinds = ['not merged', 'a build without the fix', 'a build with the fix', 'still checking']
      const shown = fixReports.filter((_, index) => kinds.includes(fixRows[index].name))
      shown.push(fixReports[fixRows.findIndex((row) => row.name === 'cannot tell: forge_rate_limited')])
      await mockReportServer(page, { reports: shown })
      const shots: Array<[string, string]> = [
        ['fix-status-task-detail', '/w/demo/tasks/261120-a01/full'],
        ['fix-status-crate', '/w/demo/crates/crate-billing'],
        ['fix-status-monitor', '/w/demo/monitor'],
      ]
      for (const [name, address] of shots) {
        await page.goto(address)
        await expect(page.locator('[data-report-fix-status]')).toHaveCount(shown.length)
        await page.locator('[data-report-card]').first().scrollIntoViewIfNeeded()
        await page.screenshot({ path: `${screenshotDir}/${name}-${width}.png` })
      }
    })
  }
})

// Class: lists. Every list reaches every report the server holds, in the
// server's order, each once, through the served offset and total.
function many(count: number, prefix: string, overrides: (index: number) => Partial<FeedbackReport> = () => ({})) {
  return Array.from({ length: count }, (_, index) =>
    report(`rpt-261127-${prefix}${String(index).padStart(5, '0')}`, {
      summary: `${prefix} ${index}`,
      last_seen: new Date(Date.UTC(2026, 10, 27, 8, 0, 0) + index * 1000).toISOString(),
      ...overrides(index),
    }),
  )
}
const countText = (page: Page) => page.locator('[data-report-list-count]')

test.describe('screenshots of pages and blocked cards', () => {
  test.skip(!screenshotDir, 'CONVEYOR_REPORT_SCREENSHOTS is not set')
  for (const width of [375, 1280]) {
    test(`renders the page controls and a blocked card at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      const server = await mockReportServer(page, {
        reports: [
          ...many(58, 'o', (index) => ({ summary: `Checkout timeout on node ${index}` })),
          { ...actReport, last_seen: '2026-11-27T11:59:59Z' },
        ],
      })
      await page.goto('/w/demo/monitor')
      await page.getByRole('button', { name: 'Next page' }).click()
      await expect(countText(page)).toHaveText('This list shows reports 51 to 59 of 59, newest first.')
      await countText(page).scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/monitor-pages-${width}.png` })
      await page.getByRole('button', { name: 'Previous page' }).click()
      const item = card(page, actReport.id)
      server.actAnswers.push({ status: 500, json: { error: 'internal error' } })
      server.listAnswer = () => ({ status: 500, json: { error: 'internal error' } })
      await item.getByRole('button', { name: 'Confirm the link to Send invoices by email' }).click()
      await expect(item.locator('[data-report-act-stale]')).toBeVisible()
      await item.scrollIntoViewIfNeeded()
      await item.screenshot({ path: `${screenshotDir}/card-blocked-${width}.png` })
    })
  }
})

test.describe('screenshots of a fix-task request sent before', () => {
  test.skip(!screenshotDir, 'CONVEYOR_REPORT_SCREENSHOTS is not set')
  for (const width of [375, 1280]) {
    test(`renders the sheet after a lost intake answer at ${width} px`, async ({ page }) => {
      // Session storage refuses the request, so the reload warning shows too.
      await page.addInitScript(() => {
        const original = Storage.prototype.setItem
        Object.defineProperty(Storage.prototype, 'setItem', {
          configurable: true,
          value(this: Storage, name: string, value: string) {
            if (this === window.sessionStorage && name.startsWith('conveyor-fix-task-intake:'))
              throw new DOMException('The quota has been exceeded.', 'QuotaExceededError')
            return original.call(this, name, value)
          },
        })
      })
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      const server = await mockReportServer(page, { reports: [fixReport] })
      await page.goto(fixAddress)
      server.loseCreateAnswers = 1
      await createFixTask(page, [])
      await expect(sheet(page).locator('[data-fix-task-intake-sent]')).toBeVisible()
      await expect(sheet(page).locator('[data-fix-task-no-storage]')).toBeVisible()
      await sheet(page).locator('[data-fix-task]').scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/fix-task-sent-before-${width}.png` })
    })

    test(`renders the sheet after Create while the browser is offline at ${width} px`, async ({ page, context }) => {
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      await mockReportServer(page, { reports: [fixReport] })
      await page.goto(fixAddress)
      await expect(description(page)).not.toHaveValue('')
      await context.setOffline(true)
      await createFixTask(page, [])
      await expect(sheet(page).getByText('This browser is offline, so the request was not sent.')).toBeVisible()
      await sheet(page).getByText('This browser is offline, so the request was not sent.').scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/fix-task-offline-${width}.png` })
    })
  }

  for (const width of [375, 1280]) {
    test(`renders the sheet while the create request is on its way at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      const server = await mockReportServer(page, { reports: [fixReport] })
      await page.goto(fixAddress)
      const held = gate()
      server.createGate = held.promise
      await createFixTask(page, [])
      await expect(sheet(page).locator('[data-fix-task-intake-live]')).toBeVisible()
      await sheet(page).locator('[data-fix-task]').scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/fix-task-live-${width}.png` })
      held.open()
    })

    test(`renders the sheet that asks for the files again after a reload at ${width} px`, async ({ page }) => {
      await page.clock.setFixedTime(now)
      await page.setViewportSize({ width, height: 1000 })
      const server = await mockReportServer(page, { reports: [fixReport] })
      await page.goto(fixAddress)
      await expect(description(page)).not.toHaveValue('')
      await sheet(page)
        .locator('input[type="file"]')
        .setInputFiles({ name: 'trace.txt', mimeType: 'text/plain', buffer: Buffer.from('stack trace') })
      server.refuseCreates = 1
      server.refuseCreateStatus = 503
      await createFixTask(page, [])
      await expect.poll(() => server.intakeKeys.length).toBe(1)
      await page.reload()
      await expect(sheet(page).locator('[data-fix-task-attach-again]')).toBeVisible()
      await sheet(page).locator('[data-fix-task]').scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${screenshotDir}/fix-task-attach-again-${width}.png` })
    })
  }
})

// Class: drafts. Each draft of the create sheet belongs to one workspace and
// one report, or to no report. After the address changes, nothing of the
// draft before shows or is sent: the new draft starts from its own saved
// request or from nothing but its own report block. A request already on its
// way keeps the snapshot it took at Create.
test.describe('each draft belongs to its workspace and report', () => {
  const otherReport = report('rpt-261127-e00041', {
    summary: 'Other report',
    links: [taskLink('lnk-e41', '261120-b02', 'Store invoice numbers')],
  })
  const reportA = `/w/demo/?create=true&report=${fixReport.id}`
  type Target = { address: string; report: FeedbackReport | null }
  const transition: { name: string; from: string; fromReport: boolean; to: Target } = {
    name: 'report A to report B',
    from: reportA,
    fromReport: true,
    to: { address: `/w/demo/?create=true&report=${otherReport.id}`, report: otherReport },
  }

  const fence = (item: FeedbackReport) => (item.id === fixReport.id ? '````````' : '```')
  const prefill = (item: FeedbackReport) => expectedDescription(item, fence(item))
  const moveTo = (page: Page, to: string) =>
    page.evaluate((target) => {
      history.pushState({}, '', target)
      dispatchEvent(new PopStateEvent('popstate'))
    }, to)
  // Every field, message, and flag of a fresh draft for the target.
  async function expectFresh(page: Page, target: Target) {
    const form = sheet(page)
    await expect(description(page)).toHaveValue(target.report ? prefill(target.report) : '')
    await expect(form.getByRole('combobox', { name: 'Repository' })).toHaveValue(target.report ? '' : 'conveyor')
    await expect(form.getByPlaceholder(/^(main|trunk)$/)).toHaveValue('')
    await expect(form.getByRole('textbox', { name: 'Plan', exact: true })).toHaveValue('')
    await expect(form.getByRole('combobox', { name: 'Plan state' })).toHaveValue('')
    await expect(form.getByRole('textbox', { name: 'Base commit' })).toHaveValue('')
    await expect(form.getByRole('checkbox', { name: 'Approve this plan' })).toHaveCount(0)
    await expect(form.locator('select:has(option[value="off"])')).toHaveValue('default')
    await expect(form.locator('details')).not.toHaveAttribute('open')
    // The dependency controls sit in the closed Advanced options, so they are
    // found by their labels even while hidden.
    await expect(form.locator('input[aria-label="Search dependency tasks"]')).toHaveValue('')
    await expect(form.locator('[aria-label^="Remove dependency"]')).toHaveCount(0)
    await expect(form.getByRole('button', { name: 'Remove trace.txt' })).toHaveCount(0)
    for (const marker of [
      '[data-fix-task-created]',
      '[data-fix-task-error]',
      '[data-fix-task-intake-sent]',
      '[data-fix-task-attach-again]',
      '[data-fix-task-no-storage]',
    ])
      await expect(form.locator(marker)).toHaveCount(0)
    if (target.report)
      await expect(form.locator('[data-fix-task]').getByRole('checkbox', { checked: true })).toHaveCount(0)
    else await expect(form.locator('[data-fix-task]')).toHaveCount(0)
    await expect(form.getByText(/repo is not registered|approving a plan/)).toHaveCount(0)
    await expect(createButton(page)).toHaveText('Create task')
  }

  // Create on the new draft sends only what the new draft holds.
  async function expectFreshPayload(page: Page, server: Server, target: Target) {
    const sent = server.created.length
    const keys = [...server.intakeKeys]
    const puts = fixPuts(server).length
    if (target.report) await sheet(page).getByRole('combobox', { name: 'Repository' }).selectOption('app')
    else await description(page).fill('A task of the new draft')
    await expect(createButton(page)).toBeEnabled()
    await createButton(page).click()
    await expect.poll(() => server.created.length).toBe(sent + 1)
    expect(server.created.at(-1)).toEqual(
      target.report
        ? { body: prefill(target.report).trim(), repo: 'app', source: 'dashboard' }
        : { body: 'A task of the new draft', repo: 'conveyor', source: 'dashboard' },
    )
    expect(server.attachments.at(-1)).toEqual([])
    expect(keys).not.toContain(server.intakeKeys.at(-1))
    if (target.report) {
      const path = `/v1/feedback-reports/${target.report.id}/fix-task`
      await expect.poll(() => fixPuts(server).length).toBe(puts + 1)
      expect(fixPuts(server).at(-1)?.path).toBe(path)
      expect(fixPuts(server).at(-1)?.body).not.toHaveProperty('cause_task_ids')
    }
  }

  type Row = {
    name: string
    set: (page: Page, server: Server, fromReport: boolean) => Promise<void>
  }
  const rows: Row[] = [
    {
      name: 'description',
      set: async (page) => {
        await description(page).fill('Draft text of A')
      },
    },
    {
      name: 'a refused intake request and its message',
      set: async (page, server, fromReport) => {
        server.refuseCreates = 1
        if (fromReport) await createFixTask(page, [])
        else {
          await description(page).fill('Draft text of A')
          await createButton(page).click()
        }
        await expect(sheet(page).getByText('repo is not registered in this workspace')).toBeVisible()
      },
    },
  ]

  // The first row of the table and the row of a refused intake request, each
  // after the change from report A to report B.
  async function startsFresh(page: Page, row: Row) {
    const server = await mockReportServer(page, {
      reports: [fixReport, otherReport],
      mergedTasks: [
        task('261120-a01', 'Send invoices by email'),
        task('261120-b02', 'Store invoice numbers'),
        task('261127-q01', 'Queued dependency', 'queued'),
      ],
    })
    await page.goto(transition.from)
    if (transition.fromReport) await expect(description(page)).not.toHaveValue('')
    else await expect(sheet(page)).toBeVisible()
    await row.set(page, server, transition.fromReport)
    await moveTo(page, transition.to.address)
    await expect(page).toHaveURL(transition.to.address)
    await expectFresh(page, transition.to)
    await expectFreshPayload(page, server, transition.to)
  }

  test.describe('description', () => {
    test('starts fresh after report A to report B', async ({ page }) => {
      await startsFresh(page, rows[0])
    })
  })

  test.describe('a refused intake request and its message', () => {
    test('starts fresh after report A to report B', async ({ page }) => {
      await startsFresh(page, rows[1])
    })
  })
})

// Class: the saved intake request of a report. The live state belongs to the
// workspace and the report, not to a sheet. Two cases with no saved request
// stay: Create, and Create while the browser is offline.
test.describe('the saved intake request of a report', () => {
  const savedKey = (page: Page) =>
    page.evaluate((id) => {
      const raw = sessionStorage.getItem(`conveyor-fix-task-intake:demo:${id}`)
      return raw ? (JSON.parse(raw) as { key: string }).key : null
    }, fixReport.id)

  // The sheet of a report with no saved request: nothing live, nothing sent,
  // no created task, and no discard control.
  async function openWithNoSavedRequest(page: Page) {
    const server = await mockReportServer(page, { reports: [fixReport] })
    await page.goto(fixAddress)
    await expect(description(page)).not.toHaveValue('')
    const form = sheet(page)
    await expect(form.locator('[data-fix-task-intake-live]')).toHaveCount(0)
    await expect(form.locator('[data-fix-task-intake-sent]')).toHaveCount(0)
    await expect(form.locator('[data-fix-task-created]')).toHaveCount(0)
    await expect(form.locator('[data-fix-task-discard]')).toHaveCount(0)
    return server
  }

  test.describe('state: none', () => {
    test('event: Create', async ({ page }) => {
      const server = await openWithNoSavedRequest(page)
      // No saved request: Create sends the form with a new key.
      expect(await savedKey(page)).toBeNull()
      await sheet(page).getByRole('combobox', { name: 'Repository' }).selectOption('app')
      await createButton(page).click()
      await expect.poll(() => server.intakeKeys.length).toBe(1)
    })

    test('event: the browser goes offline, then Create', async ({ page, context }) => {
      const server = await openWithNoSavedRequest(page)
      const keys = server.intakeKeys.length
      await context.setOffline(true)
      await sheet(page).getByRole('combobox', { name: 'Repository' }).selectOption('app')
      await createButton(page).click()
      // Offline, Create fails at once: nothing is sent, and the saved
      // request keeps its key as after a lost answer.
      await expect(sheet(page).getByText('This browser is offline, so the request was not sent.')).toBeVisible()
      await expect(sheet(page).locator('[data-fix-task-intake-sent]')).toBeVisible()
      await expect(createButton(page)).toBeEnabled()
      expect(await savedKey(page)).not.toBeNull()
      expect(server.intakeKeys).toHaveLength(keys)
      // Reconnecting sends nothing by itself.
      await context.setOffline(false)
      await page.waitForTimeout(500)
      expect(server.intakeKeys).toHaveLength(keys)
    })
  })
})
