import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Locator, type Page, test } from '@playwright/test'

// Pictures of the page around `target` at a phone width and at a desktop width.
// Every run attaches them to its report, which CI uploads. A run with
// CONVEYOR_VISUAL_CHECK_DIR set also saves them there, outside the checkout. A
// page that scrolls sideways fails the check.
export async function captureWidths(page: Page, name: string, target: Locator, height = 1200) {
  const dir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (dir) mkdirSync(dir, { recursive: true })
  const before = page.viewportSize()
  for (const width of [375, 1280]) {
    await page.setViewportSize({ width, height })
    await target.scrollIntoViewIfNeeded()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
    const file = `${name}-${width}.png`
    const body = await page.screenshot({ animations: 'disabled', ...(dir ? { path: join(dir, file) } : {}) })
    await test.info().attach(file, { body, contentType: 'image/png' })
  }
  if (before) await page.setViewportSize(before)
}
