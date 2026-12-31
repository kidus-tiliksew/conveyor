// The retry limit of the automatic fixes on the report card of the Monitor page.
// A fake server answers in the shapes internal/httpapi writes
// (reports-fixtures.ts).
import { expect, type Page, test } from '@playwright/test'
import type { FeedbackReport } from '../src/lib/types'
import { captureWidths } from './helpers/visual-check'
import { mockReportServer, now, replyMessage, report } from './reports-fixtures'

const card = (page: Page, id: string) => page.locator(`[data-report-card="${id}"]`)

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
    [
      'closed',
      {
        state: 'closed',
        in_inbox: false,
        auto_fix_paused: true,
        closed: { at: '2026-11-27T11:30:00Z', by: 'usr_operator', reason: 'Fixed.' },
      },
      null,
    ],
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
