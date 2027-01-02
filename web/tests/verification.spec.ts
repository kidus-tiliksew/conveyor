import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Locator, type Page, type Route } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'
import { fulfillBoardLanes, isBoardLanePath } from './helpers/board-lanes'
import { test } from './helpers/bounded-detail'
import { callerIdentity } from './helpers/caller-identity'
import { serveNextActionsFromActivity } from './helpers/next-action-stub'
import { captureWidths } from './helpers/visual-check'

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
const checkpointReason = 'One subject could not start on the verifier host.'
const checkpointAction = 'Configure the local database binding, then recover verification.'
const checkpointExplanation = 'No local target is configured for binding db.'
// A stored checkpoint: a missing_grant ground recorded before server grants
// were removed, and an admission refusal that the verifier reported.
const checkpointGrounds = [
  {
    kind: 'missing_grant',
    subject: { kind: 'ordinary', obligation_id: 'legacy-network' },
    permissions: [{ kind: 'network', target_binding: 'fixture' }],
    server_verified: true,
  },
  {
    kind: 'admission_refused',
    subject: { kind: 'kit', kit_id: 'supabase-kit', exercise_id: 'seed-and-read' },
    explanation: checkpointExplanation,
    permissions: [{ kind: 'database', target_binding: 'db', path: '/schema' }],
    server_verified: false,
  },
]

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
    checkpoint?: boolean
    cancel?: boolean
    // Answers a verification read in place of the fixture when it returns true.
    verification?: (route: Route, url: URL) => Promise<boolean>
  } = {},
) {
  const counts = new Map<string, number>()
  const observations: Record<string, unknown>[] = []
  // With `cancel`, the close route records each request body, and later
  // activity reads serve the closed task with its stored cancellation.
  const closeBodies: unknown[] = []
  let cancelled = false
  let release = () => {}
  const stream = new Promise<void>((resolve) => {
    release = resolve
  })
  await page.addInitScript(() => localStorage.setItem('conveyor-workspace', 'demo'))
  const context = options.checkpoint
    ? metadata(
        'current',
        {
          source_sha: sha,
          work_order_id: 'verify-1',
          claimant: 'worker-verifier',
          sealed_at: at,
          outcome: 'operator_action_required',
          reason: checkpointReason,
          required_action: checkpointAction,
        },
        'sealed',
      )
    : options.active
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
      options.checkpoint
        ? {
            ...verifyOrder('verify-1', at, 'completed'),
            checkpoint: {
              verification: {
                context_id: 'current',
                head_sha: sha,
                reason: checkpointReason,
                required_action: checkpointAction,
                grounds: checkpointGrounds,
              },
            },
          }
        : verifyOrder('verify-1', at, options.active ? 'claimed' : 'completed'),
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
    if (isBoardLanePath(path)) {
      const row = { latest_stage: 'verify', last_event_at: at, needs_attention: false }
      return fulfillBoardLanes(
        route,
        cancelled ? { done: [{ task: closedTask, ...row }] } : { verify: [{ task, ...row }] },
      )
    }
    if (path.endsWith('/activity')) return route.fulfill({ json: cancelled ? closedItem : item })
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
    if (path.includes('/verification') && (await options.verification?.(route, url))) return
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
          environment_previews: [
            { id: 'env-staging', name: 'staging', preview_url: 'https://staging.example.test/app' },
            { id: 'env-unsafe', name: 'unsafe', preview_url: 'https://ada:hunter2@unsafe.example.test' },
          ],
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
  return { counts, observations, release, closeBodies }
}

const entries = (page: Page) => page.getByRole('article', { name: 'Verification', exact: true })

const verificationRoot = '/v1/tasks/verification-fixture/verification'
const resultCollections = ['attempts', 'assertions', 'selections', 'publications', 'evidence']

// How many times each of a run's five result collections was read, in the
// order of resultCollections.
function collectionReads(counts: Map<string, number>, contextId: string) {
  return resultCollections.map(
    (collection) => counts.get(`${verificationRoot}/contexts/${contextId}/${collection}`) ?? 0,
  )
}
const unread = [0, 0, 0, 0, 0]

// With CONVEYOR_VISUAL_CHECK_DIR set, saves one verify card at one width
// outside the checkout once layout settles, and checks that the page does not
// scroll sideways (AGENTS.md, UI changes). Without it, the case runs unchanged.
async function captureVerifyCard(page: Page, entry: Locator, name: string, width: number) {
  const visualDir = process.env.CONVEYOR_VISUAL_CHECK_DIR
  if (!visualDir) return
  mkdirSync(visualDir, { recursive: true })
  await page.setViewportSize({ width, height: 900 })
  await expect(entry).toBeVisible()
  // The page scrolls inside its own panel, so the viewport grows to hold the
  // whole card and the capture is never cut off.
  const height = await entry.evaluate((element) => element.getBoundingClientRect().height)
  await page.setViewportSize({ width, height: Math.max(900, Math.ceil(height) + 400) })
  await entry.scrollIntoViewIfNeeded()
  // A running entry pulses forever, so only finite animations are awaited.
  await page.evaluate(() =>
    Promise.all(
      document
        .getAnimations()
        .filter((animation) => animation.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY)
        .map((animation) => animation.finished),
    ),
  )
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  await entry.screenshot({ path: join(visualDir, `verify-card-${name}-${width}.png`), animations: 'disabled' })
}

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
  // The preview links of the task stand beside the current run alone, and an
  // unsafe one shows no part of its text.
  const previews = entry.getByRole('region', { name: 'Preview links' })
  await expect(previews.getByRole('link')).toHaveCount(1)
  await expect(previews.getByRole('link')).toHaveAttribute('href', 'https://staging.example.test/app')
  await expect(superseded.getByRole('region', { name: 'Preview links' })).toHaveCount(0)
  await expect(entry).not.toContainText('hunter2')
  if (width > 1000) await captureWidths(page, 'preview-links-verification', previews)
  const historicalEntry = superseded.filter({ hasText: `at ${'b'.repeat(7)}` })
  const oldestEntry = superseded.filter({ hasText: `at ${'c'.repeat(7)}` })
  await expect(historicalEntry).toBeVisible()
  await expect(oldestEntry).toBeVisible()
  // An earlier run keeps its outcome in its header and reads none of its
  // results until a person opens it. The current run has read all of its own.
  const root = verificationRoot
  const resultReads = (contextId: string) => collectionReads(counts, contextId)
  await expect(historicalEntry).toContainText('Failed')
  await expect(oldestEntry).toContainText('Failed')
  await expect(superseded.getByText('Show results', { exact: true })).toHaveCount(2)
  await expect.poll(() => resultReads('current').every((reads) => reads > 0)).toBe(true)
  expect(resultReads('historical')).toEqual(unread)
  expect(resultReads('oldest')).toEqual(unread)
  if (width > 1000)
    for (const shot of [375, 1366]) await captureVerifyCard(page, historicalEntry, 'superseded-folded', shot)
  // Retained screenshots are the first thing shown; the strip reads the
  // bounded evidence list and each capture on its own.
  const strip = entry.getByRole('list', { name: 'Retained screenshots' })
  await expect(strip.getByRole('img')).toHaveCount(1)
  await expect(strip.getByRole('img')).toHaveAttribute('alt', /Integrations page/)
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
  // Opening an earlier run reads its results and shows them. A link to a run
  // opens that run by itself.
  await historicalEntry.getByText('Show results', { exact: true }).click()
  await expect(historicalEntry).toContainText('Verification failed')
  await expect.poll(() => resultReads('historical').every((reads) => reads > 0)).toBe(true)
  expect(resultReads('oldest')).toEqual(unread)
  if (width > 1000)
    for (const shot of [375, 1366]) await captureVerifyCard(page, historicalEntry, 'superseded-open', shot)
  await page.evaluate(() => {
    window.location.hash = 'verification-oldest'
  })
  await expect(oldestEntry).toContainText('Verification failed')
  await expect.poll(() => resultReads('oldest').every((reads) => reads > 0)).toBe(true)
  await expect(oldestEntry.getByText('Hide results', { exact: true })).toBeVisible()
}

test('verification entry, folds and history at 1366px', async ({ page }) => {
  await expectVerificationEntry(page, 1366)
})

test('verification entry, folds and history at 390px', async ({ page }) => {
  await expectVerificationEntry(page, 390)
})

// The task sheet shows the current run open and the earlier runs folded, and
// a person opens one. Each state is pictured at a phone width and a desktop
// width, and every run attaches the pictures to its report.
test('task sheet folds earlier verification runs and opens one on request', async ({ page }) => {
  await fixture(page)
  await page.goto('/w/demo/tasks/verification-fixture')
  const sheet = page.getByRole('dialog', { name: 'Task detail' })
  const runs = sheet
    .getByRole('list')
    .filter({ has: entries(page) })
    .first()
  await expect(entries(page).filter({ hasText: 'Verification passed' })).toBeVisible()
  await expect(sheet.getByText('Show results', { exact: true })).toHaveCount(2)
  await captureWidths(page, 'sheet-verification-runs-folded', runs, 1600)
  await entries(page)
    .filter({ hasText: `at ${'b'.repeat(7)}` })
    .getByText('Show results', { exact: true })
    .click()
  await expect(entries(page).filter({ hasText: 'Verification failed' })).toHaveCount(1)
  await captureWidths(page, 'sheet-verification-runs-open', runs, 1600)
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
  await expect(entry).toContainText('A kit pinned to an older document version stays eligible. The drift is a warning.')
  await expect(entry).not.toContainText(/grant/i)
  // The drift-only kit is eligible; the kit with a newer pin is not.
  await expect(entry).toContainText('1 not eligible for this revision')
  await captureVerifyCard(page, entry, 'drift', 1366)
  await captureVerifyCard(page, entry, 'drift', 375)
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

// component-web-task-surfaces: the running verify card offers the operator
// observation and no Permissions control. The verifier host supplies its own
// local configuration (DEC-175; req-verification-kits AC-7.3), so the page
// reads no work-order permissions.
test('operator observation retries retain one key and exclude server provenance', async ({ page }) => {
  const { counts, observations } = await fixture(page, { active: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Running' })
  const record = entry.getByRole('button', { name: 'Record observation', exact: true })
  await expect(entry).toBeVisible()
  await expect(record).toBeVisible()
  await expect(entry.getByRole('button', { name: 'Permissions', exact: true })).toHaveCount(0)
  await captureVerifyCard(page, entry, 'running', 1366)
  await captureVerifyCard(page, entry, 'running', 375)
  await record.click()
  await entry.getByLabel('Observed fact', { exact: true }).fill('The expected result is visible.')
  await entry.getByLabel('Supporting evidence IDs (comma separated)', { exact: true }).fill('e1')
  await entry.getByRole('button', { name: 'Save observation', exact: true }).click()
  await expect(entry.getByRole('alert')).toContainText('retry the same observation')
  await entry.getByRole('button', { name: 'Save observation', exact: true }).click()
  await expect(entry.getByRole('status')).toContainText('Observation recorded.')
  expect(observations).toHaveLength(2)
  expect(observations[0]).toEqual(observations[1])
  expect(Object.keys(observations[0]).sort()).toEqual(['context_id', 'fact', 'idempotency_key', 'run_id', 'supporting'])
  expect([...counts.keys()].filter((path) => path.includes('/verification/permissions'))).toEqual([])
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

const gateOf = (page: Page) => page.getByRole('region', { name: 'Human gate' })
const anyCount = /\d+ of \d+/

// Pages rows as the server does: 10 unless the read asks for more, 50 at most.
function servePage(route: Route, url: URL, rows: unknown[]) {
  const limit = Number(url.searchParams.get('limit') ?? 10)
  if (limit > 50) return route.fulfill({ status: 400, body: 'invalid verification request' })
  const start = Number(url.searchParams.get('cursor') || 0)
  const next = start + limit
  return route.fulfill({
    json: { items: rows.slice(start, next), ...(next < rows.length ? { next_cursor: String(next) } : {}) },
  })
}

const checks = (total: number, failed: number[], context = 'current') =>
  Array.from({ length: total }, (_, index) =>
    metadata(
      `${context}-check-${index + 1}`,
      {
        assertion_id: `check-${index + 1}`,
        outcome: failed.includes(index + 1) ? 'fail' : 'pass',
        required: 'true',
      },
      'evidence',
      context,
    ),
  )

// Stops chosen answers until the test lets them go.
function answerGate() {
  const waiting: Array<() => void> = []
  return {
    waiting: () => waiting.length,
    wait: () => new Promise<void>((resume) => waiting.push(resume)),
    release: () => {
      for (const resume of waiting.splice(0)) resume()
    },
  }
}

test('the check count covers every page of one verification or is not stated', async ({ page }) => {
  // Four fresh fixtures run in one test.
  test.setTimeout(90_000)
  const open = async (verification: (route: Route, url: URL) => Promise<boolean>) => {
    await fixture(page, { review: true, verification })
    await page.goto('/w/demo/tasks/verification-fixture/full')
    const entry = entries(page).filter({ hasText: `at ${sha.slice(0, 7)}` })
    await expect(entry).toBeVisible()
    return { entry, gate: gateOf(page) }
  }
  const list = (url: URL, context: string, kind: string) => url.pathname.endsWith(`/contexts/${context}/${kind}`)

  await test.step('fifteen checks with number twelve failed', async () => {
    const reads: string[] = []
    const { entry, gate } = await open(async (route, url) => {
      if (list(url, 'current', 'assertions')) {
        reads.push(`${url.searchParams.get('limit')}:${url.searchParams.get('cursor')}`)
        await servePage(route, url, checks(15, [12]))
      } else if (list(url, 'current', 'selections')) {
        const kits = Array.from({ length: 13 }, (_, index) =>
          metadata(`kit-${index}`, { kit_id: `kit-${index}`, eligibility: index ? 'ineligible' : 'eligible' }),
        )
        await servePage(route, url, kits)
      } else if (list(url, 'current', 'publications')) {
        const publications = Array.from({ length: 12 }, (_, index) =>
          metadata(`publication-${index}`, { generation: String(12 - index), current: String(index === 0) }),
        )
        await servePage(route, url, publications)
      } else return false
      return true
    })
    await expect(entry).toContainText('14 of 15 assertions passed')
    await expect(gate).toContainText('14 of 15 assertions')
    await expect(entry.getByText(/check-\d+/)).toHaveCount(15)
    const failed = entry.getByRole('listitem').filter({ hasText: 'check-12' })
    await expect(failed.getByText('Failed', { exact: true })).toHaveCount(1)
    await expect(entry).toContainText('12 not eligible for this revision')
    await expect(entry).toContainText('11 earlier generations')
    // One page of the largest size holds all fifteen.
    expect(new Set(reads)).toEqual(new Set(['50:']))
    await captureVerifyCard(page, entry, 'fifteen-checks', 1366)
    await captureVerifyCard(page, entry, 'fifteen-checks', 375)
    await captureVerifyCard(page, gate, 'gate-count', 1366)
    await captureVerifyCard(page, gate, 'gate-count', 375)
  })

  await test.step('a second page that is still loading', async () => {
    const held = answerGate()
    const { entry, gate } = await open(async (route, url) => {
      if (!list(url, 'current', 'assertions')) return false
      if (url.searchParams.get('cursor')) await held.wait()
      await servePage(route, url, checks(60, [57]))
      return true
    })
    await expect.poll(held.waiting).toBe(1)
    await expect(entry).toContainText('Loading…')
    await expect(gate).toContainText('Loading…')
    await expect(entry).not.toContainText(anyCount)
    await expect(gate).not.toContainText(anyCount)
    held.release()
    await expect(entry).toContainText('59 of 60 assertions passed')
    await expect(gate).toContainText('59 of 60 assertions')
    await expect(entry).not.toContainText('Loading…')
  })

  await test.step('a second page that fails, then a second read of another size', async () => {
    let run = checks(60, [57])
    let failing = true
    let laterReads = 0
    const held = answerGate()
    const { entry, gate } = await open(async (route, url) => {
      if (!list(url, 'current', 'assertions')) return false
      if (url.searchParams.get('cursor')) {
        laterReads++
        if (failing) {
          await route.fulfill({ status: 500, body: 'the checks are unavailable' })
          return true
        }
        await held.wait()
      }
      await servePage(route, url, run)
      return true
    })
    for (const place of [entry, gate]) {
      await expect(place.getByRole('alert')).toContainText(
        'The assertions could not be loaded: the checks are unavailable',
      )
      await expect(place).not.toContainText(anyCount)
    }
    await captureVerifyCard(page, entry, 'checks-failed', 1366)
    await captureVerifyCard(page, entry, 'checks-failed', 375)
    await captureVerifyCard(page, gate, 'gate-checks-failed', 1366)
    await captureVerifyCard(page, gate, 'gate-checks-failed', 375)
    expect(laterReads).toBe(1)
    run = checks(55, [3, 54])
    failing = false
    await gate.getByRole('button', { name: 'Retry' }).click()
    await expect.poll(held.waiting).toBe(1)
    await expect(gate).toContainText('Loading…')
    await expect(entry).not.toContainText(anyCount)
    await expect(gate).not.toContainText(anyCount)
    held.release()
    await expect(entry).toContainText('53 of 55 assertions passed')
    await expect(gate).toContainText('53 of 55 assertions')
    await expect(entry.getByText(/check-\d+/)).toHaveCount(55)
  })

  await test.step('another verification that takes over while pages load', async () => {
    const held = answerGate()
    let replaced = false
    const { gate } = await open(async (route, url) => {
      if (url.pathname.endsWith('/verification') && replaced) {
        const next = metadata('next', { ...current.metadata, source_sha: 'd'.repeat(40) }, 'sealed', 'next')
        await route.fulfill({
          json: { head_sha: 'd'.repeat(40), current_context_id: 'next', contexts: { items: [next] }, overview: {} },
        })
      } else if (list(url, 'next', 'assertions')) await servePage(route, url, checks(3, [2], 'next'))
      else if (list(url, 'current', 'assertions')) {
        if (url.searchParams.get('cursor')) await held.wait()
        // The page has left this read by the time it is answered.
        await servePage(route, url, checks(60, [57])).catch(() => undefined)
      } else return false
      return true
    })
    await expect.poll(held.waiting).toBe(1)
    replaced = true
    await page.evaluate(() =>
      (window as unknown as { __conveyorQueryClient: QueryClient }).__conveyorQueryClient.invalidateQueries({
        queryKey: ['verification-summary'],
      }),
    )
    const entry = entries(page).filter({ hasText: `at ${'d'.repeat(7)}` })
    await expect(entry).toContainText('2 of 3 assertions passed')
    await expect(gate).toContainText('2 of 3 assertions')
    held.release()
    await expect(entry.getByText(/check-\d+/)).toHaveCount(3)
    await expect(gate).toContainText('2 of 3 assertions')
  })
})

test('the merge gate keeps a failed verification read apart from a missing verification', async ({ page }) => {
  const missing = 'No sealed verification at the head under review.'
  const verdict = 'Verification passed'
  const count = '1 of 2 assertions'
  const unknown = 'The verification could not be loaded: the verification is unavailable'
  const rows = [
    { name: 'the first page fails', shot: '', failsAt: '', current: 'current', text: unknown, after: verdict },
    { name: 'a later page fails', shot: '-later', failsAt: 'earlier', current: '', text: unknown, after: missing },
    {
      name: 'a later page fails after the verdict is known',
      shot: '-earlier-runs',
      failsAt: 'earlier',
      current: 'current',
      text: 'The earlier verification runs could not be loaded: the verification is unavailable',
      after: verdict,
    },
  ]
  for (const row of rows) {
    await test.step(row.name, async () => {
      const known = row.current !== '' && row.failsAt !== ''
      const held = answerGate()
      const retried = answerGate()
      let failing = true
      let failures = 0
      const { counts } = await fixture(page, {
        review: true,
        verification: async (route, url) => {
          if (!url.pathname.endsWith('/verification')) return false
          const cursor = url.searchParams.get('cursor') ?? ''
          if (failing && cursor === '') await held.wait()
          if (failing && cursor === row.failsAt) {
            failures++
            // React's development rehearsal gives up its first read, so nobody
            // may be there to take the answer.
            await route.fulfill({ status: 500, body: 'the verification is unavailable' }).catch(() => undefined)
            return true
          }
          if (known && !failing && cursor !== '') await retried.wait()
          await route
            .fulfill({
              json: {
                head_sha: sha,
                current_context_id: row.current,
                contexts: cursor
                  ? { items: [oldest] }
                  : { items: row.current ? [current, historical] : [historical], next_cursor: 'earlier' },
                overview: {},
              },
            })
            .catch(() => undefined)
          return true
        },
      })
      await page.goto('/w/demo/tasks/verification-fixture/full')
      const gate = gateOf(page)
      await expect.poll(held.waiting).toBeGreaterThan(0)
      await expect(gate.getByRole('status').filter({ hasText: 'Loading verification…' })).toBeVisible()
      await expect(gate).not.toContainText(missing)
      held.release()
      const alert = gate.getByRole('alert')
      await expect(alert).toContainText(row.text)
      await expect(gate).not.toContainText(missing)
      await captureVerifyCard(page, gate, `gate-failed${row.shot}`, 1366)
      await captureVerifyCard(page, gate, `gate-failed${row.shot}`, 375)
      expect(failures).toBeGreaterThan(0)
      const older = entries(page).filter({ hasText: `at ${'c'.repeat(7)}` })
      if (known) {
        await expect(gate).toContainText(verdict)
        await expect(gate).toContainText(count)
        await expect(older).toHaveCount(0)
        // Every later change of the page is read, so a verdict that goes away
        // for one moment counts too.
        await page.evaluate(
          ([text, tally]) => {
            const seen = { changes: 0, lost: 0 }
            Object.assign(window, { verdictSeen: seen })
            new MutationObserver(() => {
              const shown = document.querySelector('[aria-label="Human gate"]')?.textContent ?? ''
              seen.changes++
              if (!shown.includes(text) || !shown.includes(tally)) seen.lost++
            }).observe(document.body, { childList: true, characterData: true, subtree: true })
          },
          [verdict, count],
        )
      }
      failing = false
      await alert.getByRole('button', { name: 'Retry' }).click()
      if (known) {
        await expect.poll(retried.waiting).toBe(1)
        await expect(gate).toContainText(verdict)
        await expect(gate).toContainText(count)
        retried.release()
        await expect(older).toBeVisible()
        await expect(alert).toHaveCount(0)
        const seen = await page.evaluate(
          () => (window as unknown as { verdictSeen: { changes: number; lost: number } }).verdictSeen,
        )
        expect(seen.changes).toBeGreaterThan(0)
        expect(seen.lost).toBe(0)
      }
      await expect(gate).toContainText(row.after)
      await expect(alert).toHaveCount(0)
      if (row.current !== '') return
      // No run covers the head under review, so the summary names no current
      // run. Both earlier runs still keep their results folded and unread
      // until a person opens each one.
      const historicalRun = entries(page).filter({ hasText: `at ${'b'.repeat(7)}` })
      await expect(older).toBeVisible()
      for (const run of [historicalRun, older]) {
        await expect(run).toContainText('superseded by a later revision')
        await expect(run.getByText('Show results', { exact: true })).toBeVisible()
      }
      expect(collectionReads(counts, 'historical')).toEqual(unread)
      expect(collectionReads(counts, 'oldest')).toEqual(unread)
      await captureVerifyCard(page, historicalRun, 'no-current-folded', 1366)
      await captureVerifyCard(page, historicalRun, 'no-current-folded', 375)
      await historicalRun.getByText('Show results', { exact: true }).click()
      await expect(historicalRun).toContainText('Verification failed')
      await expect.poll(() => collectionReads(counts, 'historical').every((reads) => reads > 0)).toBe(true)
      expect(collectionReads(counts, 'oldest')).toEqual(unread)
      await older.getByText('Show results', { exact: true }).click()
      await expect.poll(() => collectionReads(counts, 'oldest').every((reads) => reads > 0)).toBe(true)
    })
  }
})

// component-web-task-surfaces invariant 52; component-verification-service
// invariant 40; DEC-175(4): a stored checkpoint keeps its recorded grounds
// readable. A historical missing_grant ground shows under a neutral label, an
// admission refusal is marked verifier-reported, and each ground lists its
// declared permissions with no grant action.
test('Stored checkpoint shows history and refused admission permissions', async ({ page }) => {
  await fixture(page, { checkpoint: true })
  await page.goto('/w/demo/tasks/verification-fixture/full')
  const entry = entries(page).filter({ hasText: 'Verification checkpoint' })
  await expect(entry).toBeVisible()
  await expect(entry).toContainText(checkpointReason)
  await expect(entry).toContainText(`Required action: ${checkpointAction}`)
  const grounds = entry.getByRole('list', { name: 'Checkpoint grounds' }).getByRole('listitem')
  await expect(grounds).toHaveCount(2)
  await expect(grounds.nth(0)).toContainText(
    'Historical checkpoint: ordinary legacy-network — no attempt ran; evidence missing',
  )
  await expect(grounds.nth(0)).not.toContainText('verifier-reported')
  await expect(grounds.nth(0)).toContainText('Declared permissions: network:fixture')
  await expect(grounds.nth(1)).toContainText(
    'Admission refused: kit supabase-kit/seed-and-read — no attempt ran; evidence missing (verifier-reported)',
  )
  await expect(grounds.nth(1)).toContainText(checkpointExplanation)
  await expect(grounds.nth(1)).toContainText('Declared permissions: database:db /schema')
  // No ground ran an attempt or retained evidence, so none links one.
  await expect(grounds.getByRole('link')).toHaveCount(0)
  await expect(grounds.getByRole('button')).toHaveCount(0)
  await expect(entry).not.toContainText(/grant/i)
  await expect(entry.getByRole('button', { name: /permissions/i })).toHaveCount(0)
  await captureVerifyCard(page, entry, 'checkpoint', 1366)
  await captureVerifyCard(page, entry, 'checkpoint', 375)
})
