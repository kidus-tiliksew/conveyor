import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { serveNextActionsFromActivity } from './helpers/next-action-stub'

// Task detail opens on its Timeline tab; pin it so a persisted Flow choice
// can never hide the activity these cases check (component-web-task-surfaces,
// Activity tabs and the task flow view).
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('conveyor-task-activity-view', 'timeline'))
})

const at = '2026-09-20T10:00:00Z'
const sha = 'a'.repeat(40)
const metadata = (
  id: string,
  values: Record<string, string>,
  state = 'evidence',
  context = 'current',
  run = 'run-1',
) => ({
  id,
  context_id: context,
  run_id: run,
  state,
  at,
  metadata: values,
})
const report = 'All four fixtures passed; evidence read back from the factory.'
// A 1×1 PNG: enough for the browser to decode a retained capture.
const pixel = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=='
const current = metadata(
  'current',
  {
    source_sha: sha,
    work_order_id: 'verify-1',
    claimant: 'worker-verifier',
    attempt_count: '2',
    sealed_at: at,
    outcome: 'succeeded',
    deciding_actor: 'worker-verifier',
    disposition: 'selected_kits',
    required_action: report,
  },
  'sealed',
)
const historical = metadata(
  'historical',
  {
    source_sha: 'b'.repeat(40),
    work_order_id: 'verify-h',
    sealed_at: at,
    outcome: 'feedback',
    deciding_actor: 'earlier-verifier',
  },
  'sealed',
  'historical',
)
const oldest = metadata(
  'oldest',
  { source_sha: 'c'.repeat(40), work_order_id: 'verify-o', sealed_at: at, outcome: 'feedback' },
  'sealed',
  'oldest',
)

// Every verify execution is a job with a work order; the timeline entry finds
// its context through the order id.
const verifyJob = (id: string, started_at: string, state: 'done' | 'running') => ({
  id,
  task_id: 'verification-fixture',
  stage: 'verify',
  harness: 'codex',
  model_tier: 'operator-owned',
  runner: 'mcp',
  confinement: 'none',
  tokens_in: 0,
  tokens_out: 0,
  state,
  started_at,
  ended_at: state === 'done' ? started_at : undefined,
})
const verifyOrder = (id: string, created_at: string, state: 'completed' | 'claimed') => ({
  id,
  task_id: 'verification-fixture',
  job_id: id,
  stage: 'verify',
  state,
  claimed_by: 'worker-verifier',
  model: 'fixture-model',
  created_at,
  updated_at: created_at,
  execution_started_at: created_at,
})

async function fixture(
  page: Page,
  options: {
    viewer?: boolean
    active?: boolean
    review?: boolean
    drift?: boolean
    permissions?: boolean
    cancel?: boolean
  } = {},
) {
  const counts = new Map<string, number>()
  const observations: Record<string, unknown>[] = []
  const permissionWrites: string[] = []
  // With `cancel`, the close route records each request body, and later
  // activity reads serve the closed task with its stored cancellation.
  const closeBodies: unknown[] = []
  let cancelled = false
  let release = () => {}
  const stream = new Promise<void>((resolve) => {
    release = resolve
  })
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  const context = options.active
    ? metadata(
        'current',
        { source_sha: sha, work_order_id: 'verify-1', claimant: 'worker-verifier', attempt_count: '2' },
        'open',
      )
    : current
  const task = {
    id: 'verification-fixture',
    workspace: 'demo',
    source: 'mcp',
    title: 'Verification fixture',
    body: 'Inspect retained evidence.',
    class: 'feature',
    level: '',
    plan_state: 'not_required',
    merge_approval: true,
    policy_version: 1,
    policy_contract: {
      verify_stage: true,
      max_bounces: 10,
      stage_timeouts: { spec: '30m', implement: '4h', verify: '1h', review: '1h' },
      review: { seats: [{}] },
      refresh_review: 'delta',
    },
    repo: 'conveyor',
    base_branch: 'main',
    branch: 'conveyor/task-verification',
    state: options.review ? 'awaiting_human' : 'running',
    next_stage: options.review ? 'review' : 'verify',
    reviewed_head_sha: sha,
    created_at: at,
  }
  const reviewEvent = {
    id: 4,
    task_id: task.id,
    kind: 'review.completed',
    actor_id: 'user:reviewer',
    actor_role: 'agent',
    payload: { verdict: 'approve', summary: 'Evidence reviewed' },
    at,
    audit_available: true,
  }
  const item = {
    task,
    jobs: [
      verifyJob('verify-o', '2026-09-20T08:00:00Z', 'done'),
      verifyJob('verify-h', '2026-09-20T09:00:00Z', 'done'),
      verifyJob('verify-1', at, options.active ? 'running' : 'done'),
    ],
    events: options.review ? [reviewEvent] : [],
    interventions: [],
    checkout_available: true,
    checkout_guidance: '',
    needs_attention: false,
    at_merge_gate: Boolean(options.review),
    attachments: [],
    verification_evidence: [],
    work_orders: [
      verifyOrder('verify-o', '2026-09-20T08:00:00Z', 'completed'),
      verifyOrder('verify-h', '2026-09-20T09:00:00Z', 'completed'),
      verifyOrder('verify-1', at, options.active ? 'claimed' : 'completed'),
    ],
    spec: {
      task_id: task.id,
      version: 1,
      content: 'Inspect verification metadata and retained evidence.',
      approved: true,
      created_at: at,
    },
  }
  const closedTask = { ...task, state: 'closed', next_stage: '' }
  const closedItem = {
    ...item,
    task: closedTask,
    interventions: [
      {
        id: 9,
        task_id: task.id,
        actor_id: 'user:operator',
        actor_role: 'human',
        action: 'cancel',
        reason_code: 'cancelled',
        comment: '',
        at: '2026-09-20T10:05:00Z',
      },
    ],
  }
  await serveNextActionsFromActivity(page)
  await page.route('**/v1/**', async (route) => {
    const url = new URL(route.request().url()),
      path = url.pathname
    counts.set(path, (counts.get(path) ?? 0) + 1)
    if (path === '/v1/workspaces') return route.fulfill({ json: [{ id: 'demo', name: 'Demo' }] })
    if (path === '/v1/me')
      return route.fulfill({
        json: callerIdentity({ id: 'operator', role: options.viewer ? 'viewer' : 'operator' }, route.request()),
      })
    if (options.cancel && path === `/v1/tasks/${task.id}/close`) {
      closeBodies.push(route.request().postDataJSON())
      cancelled = true
      return route.fulfill({ json: closedTask })
    }
    if (path === '/v1/activity')
      return route.fulfill({
        json: [
          { task: cancelled ? closedTask : task, latest_stage: 'verify', last_event_at: at, needs_attention: false },
        ],
      })
    if (path.endsWith('/activity')) return route.fulfill({ json: cancelled ? closedItem : item })
    if (options.permissions && path === '/v1/work-orders/verify-1/verification/permissions') {
      // Records every write and fulfills none: opening and reviewing a grant
      // must never send one.
      if (route.request().method() !== 'GET') {
        permissionWrites.push(route.request().method())
        return route.abort()
      }
      return route.fulfill({ json: permissionView })
    }
    if (path.endsWith('/events/stream')) {
      await stream
      return route.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: {}\n\n' })
    }
    if (path.endsWith('/audit/event/4'))
      return route.fulfill({
        json: {
          kind: 'event',
          event: {
            ...reviewEvent,
            actor_owner_user_id: 'usr_reviewer_owner',
            payload: {
              ...reviewEvent.payload,
              verification_assessment: {
                context_ids: ['current'],
                run_ids: ['run-1'],
                evidence_ids: ['e1'],
                actor: 'user:reviewer',
              },
            },
          },
        },
      })
    if (path.endsWith('/verification')) {
      if (url.searchParams.get('cursor'))
        return route.fulfill({
          json: { head_sha: sha, current_context_id: 'current', contexts: { items: [oldest] }, overview: {} },
        })
      return route.fulfill({
        json: {
          head_sha: sha,
          current_context_id: 'current',
          contexts: { items: [context, historical], next_cursor: 'earlier' },
          overview: {},
        },
      })
    }
    if (path.endsWith('/observations')) {
      observations.push(route.request().postDataJSON())
      if (observations.length === 1)
        return route.fulfill({ status: 500, body: 'Response was unavailable; retry the same observation.' })
      return route.fulfill({ json: { ID: 'receipt-1', EvidenceIDs: ['observation-1'] } })
    }
    if (path.includes('/evidence/cap-1/artifacts/'))
      return route.fulfill({ contentType: 'image/png', body: Buffer.from(pixel, 'base64') })
    if (path.includes('/artifacts/'))
      return route.fulfill({ contentType: 'text/plain', body: 'Retained artifact content' })
    if (path.endsWith('/evidence/cap-1'))
      return route.fulfill({
        json: {
          Digest: 'digest-cap',
          Envelope: {
            id: 'cap-1',
            type: 'visual_capture',
            context_id: 'current',
            run_id: 'run-1',
            submitted_by: 'worker-verifier',
            captured_at: at,
            captured_by: { identity: 'fixture-browser', attribution: 'self_reported' },
            payload: {
              artifact: { artifact_id: 'shot-1' },
              media_type: 'image/png',
              capture_tool: 'playwright',
              target: 'Integrations page',
              captured_at: at,
            },
            artifacts: [{ artifact_id: 'shot-1', sha256: 'a'.repeat(64), media_type: 'image/png' }],
          },
        },
      })
    if (path.endsWith('/evidence/assert-required'))
      return route.fulfill({
        json: {
          Digest: 'digest-assert',
          Envelope: {
            id: 'assert-required',
            type: 'assertion_result',
            context_id: 'current',
            run_id: 'run-1',
            submitted_by: 'worker-verifier',
            captured_at: at,
            captured_by: { identity: 'fixture-tool', attribution: 'self_reported' },
            payload: {
              assertion_id: 'required-state',
              text: 'Selected account is shown',
              expected: 'One selected account',
              actual: '{"accounts":1}',
              outcome: 'pass',
              supporting: [{ evidence_id: 'cap-1' }, { evidence_id: 'e1' }],
            },
            artifacts: null,
          },
        },
      })
    if (path.endsWith('/evidence/e1') || path.endsWith('/evidence/e2'))
      return route.fulfill({
        json: {
          Digest: 'digest',
          Envelope: {
            id: path.endsWith('e1') ? 'e1' : 'e2',
            type: 'state_observation',
            context_id: 'current',
            run_id: 'run-1',
            submitted_by: 'worker-verifier',
            captured_at: at,
            captured_by: { identity: 'fixture-tool', attribution: 'self_reported' },
            payload: { target: 'fixture', value: 'Structured retained observation' },
            artifacts: [{ artifact_id: 'artifact-1', sha256: 'artifact-1', media_type: 'text/plain' }],
          },
        },
      })
    // Only the current context has collections; the earlier ones read empty.
    if (!path.includes('/contexts/current/')) {
      if (path.endsWith('/contexts')) return route.fulfill({ json: { items: [current] } })
      if (path.includes('/verification/')) return route.fulfill({ json: { items: [] } })
      return route.fulfill({ json: [] })
    }
    if (path.endsWith('/selections') && options.drift)
      return route.fulfill({
        json: {
          items: [
            metadata('kit', {
              kit_id: 'fixture-kit',
              digest: 'd'.repeat(64),
              eligibility: 'eligible',
              reasons: JSON.stringify([
                {
                  code: 'pin_version_drift',
                  pin: { kind: 'requirement', document_id: 'req-integrations', version: 14 },
                  message: 'requirement req-integrations: kit pins v14, authoritative v15',
                },
              ]),
            }),
            metadata('kit-ahead', {
              kit_id: 'ahead-kit',
              digest: 'e'.repeat(64),
              eligibility: 'ineligible',
              reasons: JSON.stringify([
                {
                  code: 'pin_version_drift',
                  pin: { kind: 'system_design', document_id: 'component-review', version: 1 },
                  message: 'system_design component-review: kit pins v1, authoritative v2',
                },
                {
                  code: 'pin_version_mismatch',
                  pin: { kind: 'requirement', document_id: 'req-integrations', version: 16 },
                },
              ]),
            }),
          ],
        },
      })
    if (path.endsWith('/selections'))
      return route.fulfill({
        json: {
          items: [
            metadata('kit', {
              kit_id: 'fixture-kit',
              digest: 'd'.repeat(64),
              eligibility: 'eligible',
              reasons: 'Governing pins match',
            }),
          ],
        },
      })
    if (path.endsWith('/obligations'))
      return route.fulfill({
        json: {
          items: [metadata('ordinary', { obligation_id: 'ordinary-test', description: 'Ordinary test coverage' })],
        },
      })
    if (path.endsWith('/assertions'))
      return route.fulfill({
        json: {
          items: [
            metadata('assert-required', {
              assertion_id: 'required-state',
              outcome: 'pass',
              required: 'true',
              evidence_id: 'assert-required',
            }),
            metadata('assert-optional', { assertion_id: 'optional-detail', outcome: 'fail', required: 'false' }),
          ],
        },
      })
    if (path.endsWith('/operations'))
      return route.fulfill({
        json: {
          items: [
            metadata(
              'op-1',
              { step_id: 'publish', target: 'fixture', retry_policy: 'operator_action_required' },
              'outcome_unknown',
            ),
          ],
        },
      })
    if (path.endsWith('/publications'))
      return route.fulfill({
        json: { items: [metadata('publication', { head_sha: sha, generation: '3' }, 'retrying')] },
      })
    if (path.endsWith('/attempts'))
      return route.fulfill({
        json: {
          items: [
            metadata(
              'run-1',
              {
                kind: 'kit',
                kit_id: 'fixture-kit',
                kit_version: '1.2.0',
                exercise_id: 'fixture-exercise',
                digest: 'd'.repeat(64),
                started_at: at,
                ended_at: options.active ? '' : at,
              },
              options.active ? 'running' : 'succeeded',
            ),
          ],
        },
      })
    if (path.endsWith('/evidence'))
      return route.fulfill({
        json: url.searchParams.get('cursor')
          ? { items: [metadata('e2', { type: 'state_observation', digest: 'digest-2' })] }
          : {
              items: [
                metadata('e1', { type: 'state_observation', digest: 'digest-1' }),
                metadata('cap-1', { type: 'visual_capture', digest: 'digest-cap', captured_at: at }),
              ],
              next_cursor: 'evidence-page-2',
            },
      })
    if (path.endsWith('/contexts')) return route.fulfill({ json: { items: [current] } })
    return route.fulfill({ json: { items: [] } })
  })
  return { counts, observations, release, permissionWrites, closeBodies }
}

const entries = (page: Page) => page.getByRole('article', { name: 'Verification', exact: true })

// A desktop width and a phone width, one test each.
async function expectVerificationEntry(page: Page, width: number) {
  await page.setViewportSize({ width, height: 900 })
  const { counts, release } = await fixture(page)
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Verification passed' })
  await expect(entry).toBeVisible()
  await expect(entry).toContainText('1 of 2 assertions passed')
  await expect(entry).toContainText('fixture-kit')
  await expect(entry).toContainText('fixture-exercise · required-state')
  await expect(entry).toContainText('fixture-exercise · optional-detail')
  await expect(entry).toContainText('optional')
  await expect(entry).toContainText('retrying')
  await expect(entry).toContainText('generation 3')
  // The standalone section is gone: verification lives in the timeline.
  await expect(page.getByRole('region', { name: 'Verification', exact: true })).toHaveCount(0)
  // Earlier runs are their own entries, marked as superseded; the oldest
  // sits on the second summary page and is paged in for its entry.
  const superseded = entries(page).filter({ hasText: 'superseded by a later revision' })
  await expect(superseded).toHaveCount(2)
  await expect(superseded.filter({ hasText: `at ${'b'.repeat(7)}` })).toBeVisible()
  await expect(superseded.filter({ hasText: `at ${'c'.repeat(7)}` })).toBeVisible()
  // Retained screenshots are the first thing shown; the strip reads the
  // bounded evidence list and each capture on its own.
  const strip = entry.getByRole('list', { name: 'Retained screenshots' })
  await expect(strip.getByRole('img')).toHaveCount(1)
  await expect(strip.getByRole('img')).toHaveAttribute('alt', /Integrations page/)
  const root = '/v1/tasks/verification-fixture/verification'
  expect(counts.get(`${root}/contexts/current/evidence/cap-1/artifacts/shot-1`)).toBeTruthy()
  expect(counts.get(`${root}/contexts/current/evidence/e1`)).toBeUndefined()
  expect(counts.get(`${root}/contexts/current/evidence/assert-required`)).toBeUndefined()
  const initialSummaryRequests = counts.get(root)
  release()
  await expect.poll(() => counts.get('/v1/tasks/verification-fixture/activity') ?? 0).toBeGreaterThan(1)
  expect(counts.get(root)).toBe(initialSummaryRequests)
  // The verifier's report and the collection pages stay folded until asked.
  await expect(entry).not.toContainText(report)
  await entry.locator('summary', { hasText: "Verifier's report" }).click()
  await expect(entry).toContainText(report)
  await entry.locator('summary', { hasText: /^Details$/ }).click()
  await expect(entry).toContainText(sha)
  await entry.locator('summary', { hasText: /^Attempts$/ }).click()
  await expect(entry).toContainText('1.2.0')
  // An assertion opens to what it checked and the evidence it cites: the
  // capture as an image, the observation as its value, the record behind a fold.
  await entry.getByRole('button', { name: 'Show evidence', exact: true }).first().click()
  await expect(entry).toContainText('Selected account is shown')
  await expect(entry).toContainText('One selected account')
  await expect(entry.getByRole('figure').getByRole('img')).toHaveAttribute('alt', 'Integrations page')
  await expect(entry).toContainText('Structured retained observation')
  expect(counts.get(`${root}/contexts/current/evidence/e1`)).toBeTruthy()
  expect(counts.get(`${root}/contexts/current/evidence/assert-required`)).toBeTruthy()
  await expect(entry.getByLabel('Structured evidence')).toBeHidden()
  await entry.locator('summary', { hasText: /^Raw record$/ }).click()
  await expect(entry.getByLabel('Structured evidence')).toBeVisible()
  await expect(entry.getByLabel('Structured evidence')).toContainText('required-state')
  // A thumbnail opens the full capture in a lightbox.
  await strip.getByRole('button').first().click()
  await expect(entry.locator('dialog[open]').getByRole('img')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(entry.locator('dialog[open]')).toHaveCount(0)
  await entry.locator('summary', { hasText: /^Evidence$/ }).click()
  await entry.getByRole('button', { name: 'Load more evidence', exact: true }).click()
  await entry.getByRole('button', { name: 'Open evidence e2', exact: true }).click()
  expect(counts.get(`${root}/contexts/current/evidence/e2/artifacts/artifact-1`)).toBeUndefined()
  await entry.getByRole('button', { name: 'Open artifact (text/plain)', exact: true }).last().click()
  await expect(entry.getByLabel('Artifact content')).toContainText('Retained artifact content')
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
}

test('verification entry, folds and history at 1366px', async ({ page }) => {
  await expectVerificationEntry(page, 1366)
})

test('verification entry, folds and history at 390px', async ({ page }) => {
  await expectVerificationEntry(page, 390)
})

// req-task-lifecycle-and-queue REQ-8, AC-8.2; component-task-lifecycle
// invariant 31: the cancel dialog needs no reason. A blank field sends a blank
// reason, the server records the reason code `cancelled`, and the timeline
// shows the cancellation with no reason badge. With CONVEYOR_VISUAL_CHECK_DIR
// set, it saves the open dialog at each width outside the checkout (AGENTS.md,
// UI changes).
test('an operator cancels a task without a reason', async ({ page }) => {
  const visualDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  for (const width of [375, 1366]) {
    await page.setViewportSize({ width, height: 900 })
    // Each pass installs fresh routes, which take over from the earlier ones.
    const { closeBodies } = await fixture(page, { cancel: true })
    await page.goto('/w/demo/tasks/verification-fixture/full')
    await page.getByRole('button', { name: 'Task actions' }).click()
    await page.getByRole('menuitem', { name: 'Cancel task' }).click()
    const dialog = page.getByRole('dialog', { name: 'Cancel task' })
    const field = dialog.getByLabel('Reason (optional)', { exact: true })
    await expect(field).toHaveValue('')
    await expect(field).toHaveAttribute('placeholder', 'Why are you cancelling this task?')
    await expect(field).toHaveAttribute('maxlength', '255')
    const confirm = dialog.getByRole('button', { name: 'Cancel task', exact: true })
    await expect(confirm).toBeEnabled()
    if (visualDir) {
      mkdirSync(visualDir, { recursive: true })
      await page.evaluate(() => Promise.all(document.getAnimations().map((animation) => animation.finished)))
      await page.screenshot({ path: join(visualDir, `cancel-dialog-blank-${width}.png`) })
    }
    await confirm.click()
    await expect(dialog).toHaveCount(0)
    expect(closeBodies).toEqual([{ reason: '' }])
    const row = page
      .getByRole('region', { name: 'Activity' })
      .getByRole('listitem')
      .filter({ has: page.locator('strong').getByText('Cancelled', { exact: true }) })
    await expect(row).toBeVisible()
    await expect(row.getByText('cancelled', { exact: true })).toHaveCount(0)
  }
})

// component-review invariant 23; DEC-111(1): each drifted kit pin shows next
// to its kit with the document, the kit's pinned version, and the
// authoritative version, and a drift-only kit still counts as eligible.
test('kit selection shows each drifted pin with both versions', async ({ page }) => {
  await fixture(page, { drift: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Verification passed' })
  await expect(entry).toBeVisible()
  const drift = entry.getByRole('list', { name: 'Kit pin drift' })
  await expect(drift.getByRole('listitem')).toHaveCount(2)
  await expect(drift.getByRole('listitem').first()).toContainText('fixture-kit')
  await expect(drift.getByRole('listitem').first()).toContainText(
    'requirement req-integrations: kit pins v14, authoritative v15',
  )
  await expect(drift.getByRole('listitem').last()).toContainText('ahead-kit')
  await expect(drift.getByRole('listitem').last()).toContainText(
    'system_design component-review: kit pins v1, authoritative v2',
  )
  await expect(entry).toContainText('The drift is a warning and changes no grant.')
  // The drift-only kit is eligible; the kit with a newer pin is not.
  await expect(entry).toContainText('1 not eligible for this revision')
  await entry.locator('summary', { hasText: /^Details$/ }).click()
  await entry.locator('summary', { hasText: /^Kit selection$/ }).click()
  const warnings = entry.getByRole('list', { name: 'Pin drift warnings' })
  await expect(warnings).toHaveCount(2)
  await expect(warnings.first()).toContainText(
    'Pin drift · requirement req-integrations: kit pins v14, authoritative v15',
  )
})

test('task sheet shows a running verification and viewer has no observation action', async ({ page }) => {
  await fixture(page, { viewer: true, active: true })
  await page.goto('/w/demo/tasks/verification-fixture')
  const entry = entries(page).filter({ hasText: 'Running' })
  await expect(entry).toBeVisible()
  await expect(entry).toContainText('fixture-exercise running')
  await expect(entry.getByRole('button', { name: 'Record observation' })).toHaveCount(0)
})

test('operator observation retries retain one key and exclude server provenance', async ({ page }) => {
  const { observations } = await fixture(page, { active: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Running' })
  await entry.getByRole('button', { name: 'Record observation', exact: true }).click()
  await entry.getByLabel('Observed fact', { exact: true }).fill('The expected result is visible.')
  await entry.getByLabel('Supporting evidence IDs (comma separated)', { exact: true }).fill('e1')
  await entry.getByRole('button', { name: 'Save observation', exact: true }).click()
  await expect(entry.getByRole('alert')).toContainText('retry the same observation')
  await entry.getByRole('button', { name: 'Save observation', exact: true }).click()
  await expect(entry.getByRole('status')).toContainText('Observation recorded.')
  expect(observations).toHaveLength(2)
  expect(observations[0]).toEqual(observations[1])
  expect(Object.keys(observations[0]).sort()).toEqual(['context_id', 'fact', 'idempotency_key', 'run_id', 'supporting'])
})

test('merge gate shows one verdict line and loads cited evidence independently', async ({ page }) => {
  const { counts } = await fixture(page, { review: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  await expect(entries(page).filter({ hasText: 'Verification passed' })).toBeVisible()
  await expect(page.getByText('Verification passed', { exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: 'See the run' })).toBeVisible()
  expect(counts.get('/v1/tasks/verification-fixture/audit/event/4')).toBeUndefined()
  await page.getByRole('button', { name: 'Verification relied on by review' }).click()
  await expect(page.getByText(/Review deciding actor: user:reviewer \(owned by usr_reviewer_owner\)/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Open evidence e1', exact: true })).toBeVisible()
  expect(counts.get('/v1/tasks/verification-fixture/verification/contexts/current/evidence/e1')).toBeUndefined()
})

const containerID = 'f'.repeat(64)
const permissionSubject = {
  kind: 'kit',
  kit_id: 'supabase-kit',
  kit_version: '1.0.0',
  content_digest: 'e'.repeat(64),
  exercise_id: 'seed-and-read',
}
// The two kinds of binding db arrive separated and reversed, in both the
// requirements and the granted actions.
const permissionView = {
  task_id: 'verification-fixture',
  work_order_id: 'verify-1',
  order_state: 'claimed',
  work_order_attempt_id: 'attempt-1',
  observed_at: at,
  submitted_head: sha,
  context: {
    id: 'current',
    work_order_attempt_id: 'attempt-1',
    revisions: [{ repository: 'conveyor', remote_identity: 'github.com/acme/conveyor', sha }],
    governing_pins: [],
    sealed: false,
    created_at: at,
  },
  eligibility: { state: 'eligible' },
  subjects: [
    {
      subject: permissionSubject,
      description: 'Seeds one row and reads it back.',
      exercise_kind: 'script',
      permissions: [],
      action_requirements: [
        { kind: 'database', binding: 'db', required: true },
        { kind: 'network', binding: 'api', required: true },
        { kind: 'container_use', binding: 'db', required: true },
      ],
      prerequisites: [],
      inputs: [],
      retry_policy: 'reconciliation_required',
      grant_ids: ['grant-1'],
    },
  ],
  grants: [
    {
      id: 'grant-1',
      request_key: 'key-1',
      context_id: 'current',
      work_order_id: 'verify-1',
      work_order_attempt_id: 'attempt-1',
      subject: permissionSubject,
      actions: [
        { kind: 'database', binding: 'db', target: 'postgres://127.0.0.1:54322' },
        { kind: 'network', binding: 'api', target: 'https://127.0.0.1:54321' },
        { kind: 'container_use', binding: 'db', target: `docker-id:${containerID}` },
      ],
      contract_digest: 'c'.repeat(64),
      revisions: [{ repository: 'conveyor', remote_identity: 'github.com/acme/conveyor', sha }],
      actor: 'user:operator',
      created_at: at,
    },
  ],
}

// Approved plan v1 §1 copy; cases PD-01 to PD-11 (independent intent cases).
const containerScope =
  'The exercise runs any command inside this existing container. It does not create, stop, or remove it.'
const databaseScope =
  'The exercise can reach every database and login on this server. Conveyor does not limit it to one database.'
const admission = "This grant admits the kit's code and does not confine it."

test('permissions disclosure shows bound container and database scope', async ({ page }) => {
  const { permissionWrites } = await fixture(page, { active: true, permissions: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Running' })
  await entry.getByRole('button', { name: 'Permissions', exact: true }).click()
  const subjects = entry.getByRole('region', { name: 'Subjects' })
  await subjects.getByRole('button', { name: 'Select', exact: true }).click()
  const request = entry.getByRole('region', { name: 'Grant request' })
  const grants = entry.getByRole('region', { name: 'Grants' })

  // PD-02, PD-04: requirements carry the scope and group binding db.
  const requirements = subjects.getByRole('listitem')
  await expect(requirements).toHaveCount(3)
  await expect(requirements.nth(0)).toContainText('network · binding api')
  await expect(requirements.nth(1)).toContainText('container_use · binding db')
  await expect(requirements.nth(1)).toContainText(`${containerScope} ${admission}`)
  await expect(requirements.nth(2)).toContainText('database · binding db')
  await expect(requirements.nth(2)).toContainText(`${databaseScope} ${admission}`)

  // PD-01, PD-05: editors follow the grouping and show the kind placeholders.
  const editors = request.getByRole('group')
  await expect(editors).toHaveCount(3)
  await expect(editors.nth(0)).toContainText('network')
  const container = editors.nth(1)
  const database = editors.nth(2)
  await expect(container.getByLabel('Target')).toHaveAttribute('placeholder', 'docker-id:<full container ID>')
  await expect(container.getByLabel('Target')).toHaveValue('')
  await expect(container).toContainText(containerScope)
  await expect(database.getByLabel('Target')).toHaveAttribute(
    'placeholder',
    'postgres://127.0.0.1:<port> or mysql://127.0.0.1:<port>',
  )
  await expect(database.getByLabel('Target')).toHaveValue('')
  await expect(database).toContainText(databaseScope)

  // PD-07, PD-08, PD-09: the command names this factory, one action per
  // requirement in grouped order, and placeholders only.
  const origin = new URL(page.url()).origin
  await expect(request.locator('code').filter({ hasText: /^conveyor / })).toHaveText(
    `conveyor --server '${origin}' --workspace 'demo' verification permissions grant 'verify-1'` +
      ` --subject 'kit:supabase-kit/seed-and-read'` +
      ` --action 'network:api=<https origin>'` +
      ` --action 'container_use:db=docker-id:<full container ID>'` +
      ` --action 'database:db=<postgres or mysql>://127.0.0.1:<port>'` +
      ` --request-key '<stable-key>'`,
  )

  // PD-03, PD-06: granted actions show exact targets, grouped, with scope.
  const granted = grants.getByRole('list', { name: 'Granted actions' }).getByRole('listitem')
  await expect(granted).toHaveCount(3)
  await expect(granted.nth(0)).toHaveText('network api → https://127.0.0.1:54321')
  await expect(granted.nth(1)).toHaveText(`container_use db → docker-id:${containerID}${containerScope} ${admission}`)
  await expect(granted.nth(2)).toHaveText(`database db → postgres://127.0.0.1:54322${databaseScope} ${admission}`)

  // PD-10: filling the grouped editors keeps each target on its own slot.
  const newID = '0123456789abcdef'.repeat(4)
  await container.getByLabel('Target').fill(`docker-id:${newID}`)
  await database.getByLabel('Target').fill('postgres://127.0.0.1:54399')
  await editors.nth(0).getByLabel('Target').fill('https://127.0.0.1:54398')
  await request.getByRole('button', { name: 'Review request', exact: true }).click()
  const preview = JSON.parse((await request.locator('pre').textContent()) ?? '{}')
  expect(preview.actions).toEqual([
    { kind: 'database', binding: 'db', target: 'postgres://127.0.0.1:54399' },
    { kind: 'network', binding: 'api', target: 'https://127.0.0.1:54398' },
    { kind: 'container_use', binding: 'db', target: `docker-id:${newID}` },
  ])

  // PD-11: reviewing previews only; no grant was sent.
  expect(permissionWrites).toEqual([])
})
