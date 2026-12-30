// The Start interview over a mocked server. These tests prove what the page
// shows and sends. The Go tests of internal/httpapi/interviews.go and
// interview_build.go prove the server and its permissions, and no test here
// proves that an agent inspects a repository.
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { expect, type Page, test } from '@playwright/test'
import type { InterviewDecisionMode, InterviewState } from '../src/lib/types'
import { agentState, InterviewServer } from './helpers/interview'
import { installQueryClientProbe, withQueryClient } from './helpers/query-client'

const interviews = '/v1/workspaces/demo/interviews'

async function open(page: Page, path: string, prepare?: (server: InterviewServer) => void) {
  const server = new InterviewServer()
  prepare?.(server)
  await installQueryClientProbe(page)
  await server.serve(page)
  await page.goto(path)
  return server
}

// Reads the person's permissions again, as the shell does after a refusal.
async function refreshIdentity(page: Page) {
  await withQueryClient(
    page,
    (client, queryKey) =>
      (client as unknown as { invalidateQueries(filter: { queryKey: string[] }): Promise<void> }).invalidateQueries({
        queryKey,
      }),
    ['caller-identity', 'demo'],
  )
}

const heading = (page: Page, name: string | RegExp) => page.getByRole('heading', { level: 1, name })
const outline = (page: Page) => page.getByRole('region', { name: 'Your outline' })
const next = (page: Page) => page.getByRole('button', { name: 'Continue', exact: true })

test('a new workspace opens Start, and a skip writes nothing', async ({ page }) => {
  const server = await open(page, '/workspaces/new')
  await page.getByLabel('Name').fill('Bakery')
  await page.getByRole('button', { name: 'Create workspace' }).click()
  await expect(page).toHaveURL(/\/w\/bakery\/start$/)
  await expect(heading(page, 'What do you want to build?')).toBeFocused()
  await expect(page.getByRole('navigation')).toHaveCount(0)
  await page.getByRole('link', { name: 'Skip Start' }).click()
  await expect(page).toHaveURL(/\/w\/bakery\/$/)
  await expect(page.getByRole('navigation').first()).toBeVisible()
  expect(server.writes.map((write) => write.path)).toEqual(['/v1/workspaces'])
  // An ordinary visit to a workspace never enters Start.
  await page.goto('/w/demo/')
  await expect(page).toHaveURL(/\/w\/demo\/$/)
})

test('answers grow the outline, and a skip leaves its topic undecided', async ({ page }) => {
  const server = await open(page, '/w/demo/start')
  await page.getByLabel('Or use your own words').fill('Customers order bread ahead.')
  await next(page).click()
  await expect(page).toHaveURL(/interview=int_new/)
  await expect(heading(page, 'What must a person be able to do first?')).toBeFocused()
  await expect(page.getByRole('heading', { level: 1 })).toHaveCount(1)
  // The choices are one radio group, so the arrow keys move through them.
  await page.getByRole('radio').first().focus()
  await page.keyboard.press('ArrowDown')
  await expect(page.getByRole('radio', { name: 'Find what they need' })).toBeChecked()
  await next(page).click()
  await expect(
    outline(page).locator('[data-requirement="dash-goal"] [data-requirement="dash-behavior-1"]'),
  ).toBeVisible()
  await expect(heading(page, 'How will you know that this works?')).toBeVisible()
  await page.getByRole('button', { name: 'Skip this question' }).click()
  await expect(outline(page).getByRole('region', { name: 'Not decided yet' })).toContainText('How you know it works')
  await expect(heading(page, 'How much of the engineering do you want to decide?')).toBeVisible()

  expect(server.writes[0]).toMatchObject({ method: 'POST', path: interviews, proof: '1', authorization: undefined })
  const last = server.states().at(-1) as InterviewState
  expect(last.questions.map(({ id, status, answer }) => ({ id, status, answer }))).toEqual([
    { id: 'dash-goal', status: 'answered', answer: { choice_id: null, text: 'Customers order bread ahead.' } },
    { id: 'dash-behavior-1', status: 'answered', answer: { choice_id: 'choice-2', text: null } },
    { id: 'dash-success-1', status: 'skipped', answer: null },
  ])
  expect(last.current_question_id).toBeNull()
  expect(last.requirements).toEqual([
    { id: 'dash-goal', parent_id: null, text: 'Customers order bread ahead.', acceptance_criteria: [] },
    { id: 'dash-behavior-1', parent_id: 'dash-goal', text: 'Find what they need', acceptance_criteria: [] },
  ])
  // A later answer to the skipped topic adds its check to the behavior.
  await outline(page)
    .getByRole('button', { name: /^Answer now/ })
    .click()
  await page.getByLabel('Or use your own words').fill('The order shows its pickup day.')
  await next(page).click()
  await expect(outline(page).locator('[data-requirement="dash-behavior-1"]')).toContainText('pickup day')
})

test('an agent draft resumes in full, and a save keeps every other field', async ({ page }) => {
  const before = agentState()
  const server = await open(page, '/w/demo/requirements', (it) => it.add('int_agent', before, 7))
  await page.getByRole('button', { name: 'Resume interview' }).click()
  await page.getByRole('link', { name: /New area in bakery/ }).click()
  await expect(heading(page, 'Can a customer change an order after they pay?')).toBeVisible()
  await expect(page.getByText('Customers read the menu.')).toBeAttached()
  await expect(outline(page)).toContainText('The daily email stays.')
  await expect(outline(page)).toContainText('One adapter holds the payment service.')
  await expect(outline(page).getByRole('region', { name: 'Not decided yet' })).toContainText('Guests')
  await expect(page.getByRole('button', { name: 'Decision mode: Auto' })).toBeVisible()
  await page.getByText('Your answers (2)').click()
  await expect(page.getByText('Skipped, so not decided yet')).toBeVisible()
  expect(server.writes).toEqual([])

  await page.getByRole('radio', { name: 'No', exact: true }).check()
  await next(page).click()
  await expect(heading(page, 'What do you want to do next?')).toBeVisible()
  const questions = structuredClone(before.questions)
  questions[2] = { ...questions[2], status: 'answered', answer: { choice_id: 'no', text: null } }
  expect(server.writes).toHaveLength(1)
  expect(server.writes[0]).toMatchObject({ method: 'PUT', path: `${interviews}/int_agent` })
  expect(server.writes[0].body).toEqual({
    expected_revision: 7,
    state: { ...before, questions, current_question_id: null },
  })
})

test('Add area waits for the agent to read the code, then asks what must stay', async ({ page }) => {
  const server = await open(page, '/w/demo/requirements')
  await page.getByRole('link', { name: 'Add area' }).click()
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(heading(page, 'Let your agent read bakery first')).toBeVisible()
  await expect(page.getByText(/Continue the Conveyor requirement interview int_new in workspace demo/)).toBeVisible()
  await expect(page.getByText(/Ask only product and safety questions until I choose/)).toBeVisible()
  expect(server.states()[0]).toMatchObject({ project_kind: 'existing', repository: 'bakery', existing_behavior: '' })

  // The agent saves its summary. The page changes only when the person asks.
  server.add('int_new', { ...server.state('int_new'), existing_behavior: 'Customers read the menu.' }, 2)
  // An untouched form closes, because it shows the draft from before.
  await outline(page).getByRole('button', { name: 'Edit', exact: true }).click()
  await page.getByRole('button', { name: 'Show what the agent saved' }).click()
  await expect(page.getByRole('form', { name: 'Edit what must stay' })).toHaveCount(0)
  await expect(heading(page, 'What must stay as it is now?')).toBeVisible()
  await expect(page.getByText('Customers read the menu.')).toBeVisible()
  await page.getByLabel('Or use your own words').fill('The menu stays public.')
  // The draft does not hold this question yet, and its text is still protected.
  await page.getByRole('button', { name: 'Decision mode: Not set' }).click()
  await expect(page.getByText('Your answer to "What must stay as it is now?" is not saved.')).toBeVisible()
  await page.getByRole('button', { name: 'Open it' }).click()
  await expect(page.getByLabel('Or use your own words')).toHaveValue('The menu stays public.')
  await next(page).click()
  await expect(heading(page, 'What do you want to add or change?')).toBeVisible()
  await expect(outline(page).getByRole('region', { name: 'What must stay' })).toContainText('The menu stays public.')
  expect(server.states().at(-1)).toMatchObject({
    preservation_notes: ['The menu stays public.'],
    existing_behavior: 'Customers read the menu.',
    requirements: [],
  })
})

test('a goal for new code never answers the goal for existing code', async ({ page }) => {
  const server = await open(page, '/w/demo/start')
  const first = page.getByRole('radio', { name: 'A website where customers can book or buy' })
  await first.check()
  await page.getByRole('radio', { name: 'From code I have' }).check()
  await page.getByRole('radio', { name: 'From nothing' }).check()
  await expect(first).toBeChecked()
  await page.getByRole('radio', { name: 'From code I have' }).check()
  await page.getByRole('button', { name: 'Start', exact: true }).click()
  await expect(heading(page, 'Let your agent read bakery first')).toBeVisible()
  server.add('int_new', { ...server.state('int_new'), existing_behavior: 'Customers read the menu.' }, 2)
  await page.getByRole('button', { name: 'Show what the agent saved' }).click()
  await page.getByRole('button', { name: 'Skip this question' }).click()
  await expect(heading(page, 'What do you want to add or change?')).toBeVisible()
  await expect(page.getByRole('radio', { name: 'People can do something new' })).not.toBeChecked()
  await expect(next(page)).toBeDisabled()
})

test('the outline edits in place, and a removal settles every broken link first', async ({ page }) => {
  // The second ID is also the name of a property that every object inherits.
  const named = { ...agentState().decisions[0], id: 'constructor', statement: 'Payments stay in one module.' }
  const before = agentState({ decisions: [...agentState().decisions, named] })
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', before))
  await outline(page).getByRole('button', { name: 'Edit: A customer can order bread ahead.' }).click()
  await page.getByLabel('What people can do').fill('A customer can order bread and cake.')
  // An answer can change the item under an open form, so the question waits for it.
  await expect(page.getByRole('radio', { name: 'No', exact: true })).toBeDisabled()
  await expect(page.getByText('Save or cancel your change in the outline first.')).toBeVisible()
  await expect(next(page)).toBeDisabled()
  await page.getByRole('button', { name: 'Add check' }).click()
  await page.getByLabel('Check 2', { exact: true }).fill('The customer sees the price.')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(outline(page)).toContainText('The customer sees the price.')
  expect(server.state('int_agent').requirements[0]).toMatchObject({
    id: 'r-order',
    text: 'A customer can order bread and cake.',
    acceptance_criteria: [before.requirements[0].acceptance_criteria[0], { text: 'The customer sees the price.' }],
  })

  await outline(page)
    .getByRole('button', { name: /^Edit decision: One database/ })
    .click()
  await page.getByLabel('How stored data stays separate and safe to change').fill('Each migration can run again.')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(outline(page)).toContainText('Each migration can run again.')
  expect(server.state('int_agent').decisions).toEqual([
    { ...before.decisions[0], storage_notes: 'Each migration can run again.' },
    named,
  ])

  await outline(page)
    .getByRole('button', { name: /^Remove: A customer can order/ })
    .click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('This also removes 1 requirement below it')
  await expect(dialog.getByRole('button', { name: 'Remove', exact: true })).toBeDisabled()
  const linked = (name: string) => dialog.getByRole('group', { name })
  await linked('One database').getByRole('radio', { name: 'Keep the decision without this link' }).check()
  await expect(dialog.getByRole('button', { name: 'Remove', exact: true })).toBeDisabled()
  await linked('Payments stay').getByRole('radio', { name: 'Remove the decision too' }).check()
  await dialog.getByRole('button', { name: 'Remove', exact: true }).click()
  await expect(dialog).toBeHidden()
  expect(server.state('int_agent')).toMatchObject({
    requirements: [],
    decisions: [{ id: 'd-orders', requirement_ids: [] }],
  })
})

test('each stop of the dial saves only a proposal, and Build can still keep the workspace mode', async ({ page }) => {
  const saved = { ...agentState({ project_kind: 'new', proposed_mode: null, current_question_id: null }) }
  const cases: { label: string; mode: InterviewDecisionMode; yours: number; person: boolean; merge: string }[] = [
    { label: 'Ask', mode: 'ask', yours: 4, person: true, merge: 'You approve its plan and its merge.' },
    { label: 'Auto', mode: 'auto', yours: 3, person: true, merge: 'You approve its plan and its merge.' },
    {
      label: 'Product-only',
      mode: 'product_only',
      yours: 2,
      person: false,
      merge: 'It needs no routine plan or merge approval.',
    },
  ]
  const server = await open(page, '/w/demo/requirements')
  for (const { label, mode, yours, person, merge } of cases) {
    server.add(`int_${mode}`, structuredClone(saved))
    await page.goto(`/w/demo/start?interview=int_${mode}`)
    await expect(next(page)).toBeDisabled()
    await page.getByText(label, { exact: true }).click()
    await expect(page.getByText('You decide', { exact: true })).toHaveCount(yours)
    await expect(page.getByText(/Approvals that the risk policy of the workspace requires stay on/)).toBeVisible()
    await next(page).click()
    await expect(heading(page, 'What do you want to do next?')).toBeVisible()
    expect(server.state(`int_${mode}`)).toEqual({ ...saved, proposed_mode: { mode, scope: 'workspace' } })
    // The question that the agent set aside is not asked here in any mode.
    await expect(page.getByText('Can a customer change an order after they pay?')).toHaveCount(0)
    await expect(page.getByText(/1 question waits for your agent/)).toBeVisible()
    await page.getByRole('button', { name: 'Review and build' }).click()
    await expect(page.getByRole('radio', { name: /^Keep Ask/ })).not.toBeChecked()
    await page.getByRole('radio', { name: new RegExp(`^Use ${label}`) }).check()
    await expect(page.getByText('You decide this one')).toHaveCount(person ? 1 : 0)
    await expect(page.getByText(merge)).toBeVisible()
    await expect(page.getByText(/risk policy of the workspace can still require/)).toBeVisible()
    await page.getByRole('radio', { name: /^Keep Ask/ }).check()
    await expect(page.getByText('You decide this one')).toHaveCount(1)
  }
  expect(server.writes.every((write) => write.method === 'PUT' && !write.path.endsWith('/build'))).toBe(true)

  // A narrower mode sets the agent's waiting question aside for the agent to
  // check. The agent can then remove it or ask it again, and the text stays.
  const technical = 'Can a customer change an order after they pay?'
  for (const then of ['removed', 'answered alike', 'asked again']) {
    server.add('int_ask', agentState({ proposed_mode: { mode: 'ask', scope: 'crate' } }))
    await page.goto('/w/demo/start?interview=int_ask')
    await page.getByLabel('Or use your own words').fill('Half an answer')
    await page.getByRole('button', { name: 'Decision mode: Ask' }).click()
    await page.getByText('Product-only', { exact: true }).click()
    await next(page).click()
    await expect(page.getByText(/Never ask a stack, schema, or architecture question/)).toBeVisible()
    await expect(heading(page, 'What do you want to do next?')).toBeVisible()
    const saved = server.state('int_ask')
    expect(saved).toMatchObject({
      proposed_mode: { mode: 'product_only', scope: 'crate' },
      current_question_id: null,
    })
    // Nothing here offers or names the question.
    await expect(page.getByText('Half an answer')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Open it' })).toHaveCount(0)
    await expect(page.getByText(technical)).toHaveCount(0)

    const writes = server.writes.length
    const refresh = page.getByRole('button', { name: 'Show what the agent saved' })
    if (then === 'asked again') {
      server.add('int_ask', { ...saved, current_question_id: 'q-change' }, 9)
      await refresh.click()
      await expect(page.getByLabel('Or use your own words')).toHaveValue('Half an answer')
      continue
    }
    const review = page.getByRole('button', { name: 'Review and build' })
    if (then === 'answered alike') {
      const answer = { choice_id: null, text: 'Half an answer' }
      const questions = saved.questions.map((item) =>
        item.id === 'q-change' ? { ...item, status: 'answered' as const, answer } : item,
      )
      server.add('int_ask', { ...saved, questions }, 9)
      await refresh.click()
      await expect(page.getByRole('button', { name: 'Drop it' })).toHaveCount(0)
      await expect(review).toBeEnabled()
      continue
    }
    server.add('int_ask', { ...saved, questions: saved.questions.filter((item) => item.id !== 'q-change') }, 9)
    await refresh.click()
    await expect(page.getByText(/for a question that your agent removed/)).toBeVisible()
    await expect(page.getByText('Half an answer')).toBeVisible()
    await expect(page.getByText(technical)).toHaveCount(0)
    await expect(review).toBeDisabled()
    await page.getByRole('button', { name: 'Drop it' }).click()
    await expect(page.getByText('Half an answer')).toHaveCount(0)
    await expect(refresh).toBeEnabled()
    await review.click()
    await expect(heading(page, 'Here is what Build will create')).toBeVisible()
    expect(server.writes).toHaveLength(writes)
  }
})

test('a refused save keeps the text, and a conflict waits for the person', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', agentState()))
  await page.getByLabel('Or use your own words').fill('Only before noon.')
  server.next = { status: 503, body: { message: 'The server is busy.' } }
  await next(page).click()
  await expect(page.getByRole('alert')).toContainText('The server is busy.')
  await expect(page.getByLabel('Or use your own words')).toHaveValue('Only before noon.')
  expect(server.writes).toHaveLength(1)

  // The agent saves first, so the next save is refused and nothing repeats it.
  const latest = agentState({ requirements: [{ ...agentState().requirements[0], text: 'The agent wrote this.' }] })
  latest.decisions = []
  server.add('int_agent', latest, 5)
  await next(page).click()
  await expect(page.getByRole('alert')).toContainText('Another client saved this interview first.')
  await expect(next(page)).toBeDisabled()
  await page.getByRole('button', { name: 'Show the latest draft' }).click()
  await expect(outline(page)).toContainText('The agent wrote this.')
  await expect(page.getByRole('region', { name: 'Text that was not saved' })).toContainText('Only before noon.')
  expect(server.writes).toHaveLength(2)

  await page.getByLabel('Or use your own words').fill('Only before noon.')
  await next(page).click()
  await expect(heading(page, 'What do you want to do next?')).toBeVisible()
  expect(server.writes[2].body).toMatchObject({ expected_revision: 5, state: { requirements: latest.requirements } })
})

test('Save and leave waits for the server, and other ways out protect the text', async ({ page }) => {
  const server = await open(page, '/w/demo/requirements', (it) => it.add('int_agent', agentState()))
  await page.getByRole('button', { name: 'Resume interview' }).click()
  await page.getByRole('link', { name: /New area/ }).click()
  await page.getByLabel('Or use your own words').fill('Until the evening before.')
  await page.goBack()
  await expect(page.getByRole('dialog', { name: 'Leave without your text?' })).toBeVisible()
  await page.getByRole('button', { name: 'Stay here' }).click()
  await expect(page.getByLabel('Or use your own words')).toHaveValue('Until the evening before.')

  // An answer that waits on a closed question is still protected.
  await page.getByRole('button', { name: 'Back', exact: true }).click()
  await expect(
    page.getByText('Your answer to "Can a customer change an order after they pay?" is not saved.'),
  ).toBeVisible()
  await page.getByRole('button', { name: 'Save and leave' }).click()
  await page.getByRole('button', { name: 'Stay here' }).click()
  expect(server.writes).toEqual([])
  await page.getByRole('button', { name: 'Open it' }).click()
  await expect(page.getByLabel('Or use your own words')).toHaveValue('Until the evening before.')

  let release = () => {}
  server.hold = new Promise((resolve) => {
    release = resolve
  })
  await page.getByRole('button', { name: 'Save and leave' }).click()
  await expect(outline(page)).toContainText('Saving')
  await expect(page).toHaveURL(/\/start\?interview=int_agent/)
  release()
  await expect(page).toHaveURL(/\/w\/demo\/requirements/)
  expect(server.state('int_agent').questions[2].answer).toEqual({ choice_id: null, text: 'Until the evening before.' })
  expect(server.writes).toHaveLength(1)
})

test('a late first save never replaces the interview that the person opened', async ({ page }) => {
  const server = await open(page, '/w/demo/start', (it) => it.add('int_agent', agentState()))
  await page.getByLabel('Or use your own words').fill('Customers order bread ahead.')
  let release = () => {}
  server.hold = new Promise((resolve) => {
    release = resolve
  })
  await next(page).click()
  await page.getByRole('button', { name: 'Open a saved interview' }).click()
  await page.getByRole('link', { name: /New area in bakery/ }).click()
  await expect(page.getByRole('dialog', { name: 'Leave without your text?' })).toBeVisible()
  await page.getByRole('button', { name: 'Leave without it' }).click()
  await expect(heading(page, /change an order/)).toBeVisible()
  const answered = page.waitForResponse((response) => response.request().method() === 'POST')
  release()
  await answered
  await expect(page).toHaveURL(/interview=int_agent/)
  await expect(outline(page)).toContainText('A customer can order bread ahead.')
  await expect(outline(page)).not.toContainText('Customers order bread ahead.')
})

test('Build sends exactly what the person reviewed, once, and opens Requirements', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', agentState(), 4))
  await page.getByRole('button', { name: 'Review and build' }).click()
  const build = page.getByRole('button', { name: 'Build', exact: true })
  await expect(page.getByRole('region', { name: 'Requirements (2)' })).toContainText(
    'A failed payment creates no order.',
  )
  await expect(page.getByRole('region', { name: 'First tasks (1)' })).toContainText('Build: A customer can order bread')
  await expect(page.getByRole('region', { name: 'Not decided yet' })).toContainText('Guests')
  await expect(build).toBeDisabled()
  await page.getByRole('radio', { name: /^Use Auto/ }).check()
  await expect(page.getByText('1 decision waits for you.')).toBeVisible()
  await expect(page.getByText('Is one database the right place for every order?')).toBeVisible()
  await page.getByLabel('I read this decision and take it as mine').check()

  let release = () => {}
  server.hold = new Promise((resolve) => {
    release = resolve
  })
  await build.dblclick()
  await expect(page.getByRole('button', { name: 'Building' })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Decision mode: Auto' })).toBeDisabled()
  release()
  await expect(page).toHaveURL(/\/w\/demo\/requirements\?requirement=req-r-order$/)
  await expect(page.getByText('A customer pays for the order on the site.').first()).toBeVisible()
  expect(server.writes).toEqual([
    {
      method: 'POST',
      path: `${interviews}/int_agent/build`,
      proof: '1',
      authorization: undefined,
      body: {
        expected_revision: 4,
        review_digest: 'digest-4-3',
        requirement_refs: ['ref-r-order-4', 'ref-r-pay-4'],
        decision_refs: ['ref-d-orders-4'],
        human_reviewed_decision_ids: ['d-orders'],
        mode: { mode: 'auto', scope: 'crate' },
      },
    },
  ])
})

test('a stale or refused Build shows why and needs another review', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', agentState()))
  await page.getByRole('button', { name: 'Review and build' }).click()
  const build = page.getByRole('button', { name: 'Build', exact: true })
  const accept = page.getByLabel('I read this decision and take it as mine')
  const agree = async () => {
    await page.getByRole('radio', { name: /^Keep Ask/ }).check()
    await accept.check()
  }
  await agree()
  // A change of the mode takes back what the person accepted under the other one.
  await page.getByRole('radio', { name: /^Use Auto/ }).check()
  await expect(accept).not.toBeChecked()
  await agree()
  server.configVersion = 9
  await build.click()
  await expect(page.getByRole('alert')).toContainText('changed after you read this review')
  await expect(page.getByRole('radio', { name: /^Keep Ask/ })).not.toBeChecked()
  await expect(build).toBeDisabled()
  expect(server.writes).toHaveLength(1)

  await agree()
  server.next = {
    status: 409,
    body: {
      error: 'decision_needs_person',
      message: 'A person must review these decisions before the Build.',
      problems: [{ local_id: 'd-orders', message: 'This decision spends money.' }],
    },
  }
  await build.click()
  const decisions = page.getByRole('region', { name: 'Decisions (1)' })
  await expect(decisions.getByRole('alert')).toHaveText('This decision spends money.')
  expect(server.writes.at(-1)?.body).toMatchObject({ review_digest: 'digest-1-9', mode: null })
  // Change opens the item's own form in the outline.
  await decisions.getByRole('button', { name: /^Change/ }).click()
  await expect(page.getByRole('form', { name: 'Edit proposed decision' })).toBeVisible()
})

test('an unclear Build answer is read before anything else, and a built interview never builds again', async ({
  page,
}) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) =>
    it.add('int_agent', agentState({ decisions: [], proposed_mode: null })),
  )
  await page.getByRole('button', { name: 'Review and build' }).click()
  await expect(page.getByText(/The workspace mode stays Ask/)).toBeVisible()
  server.next = 'drop'
  server.failBuildReads = true
  await page.getByRole('button', { name: 'Build', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('Conveyor gave no clear answer')
  await expect(page.getByRole('button', { name: 'Build', exact: true })).toHaveCount(0)
  server.failBuildReads = false
  await page.getByRole('button', { name: 'Check the result' }).click()
  await expect(page).toHaveURL(/\/w\/demo\/requirements/)
  await page.goto('/w/demo/start?interview=int_agent')
  await expect(page).toHaveURL(/\/w\/demo\/requirements/)
  expect(server.writes).toHaveLength(1)
})

test('a missing repository keeps the draft and says how to add one', async ({ page }) => {
  const draft = agentState({ repository: '', decisions: [], proposed_mode: null })
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => {
    it.repos = []
    it.add('int_agent', draft)
  })
  await page.getByRole('button', { name: 'Review and build' }).click()
  await expect(page.getByText('The draft names no repository.')).toBeVisible()
  await expect(page.getByRole('link', { name: 'Add a repository on the Workspace page' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Build', exact: true })).toBeDisabled()
  server.repos = ['bakery', 'shop']
  await page.getByRole('button', { name: 'Check again' }).click()
  await page.getByLabel('Repository', { exact: true }).selectOption('shop')
  await page.getByRole('button', { name: 'Use this repository' }).click()
  await expect(page.getByRole('button', { name: 'Build', exact: true })).toBeEnabled()
  expect(server.states()).toEqual([{ ...draft, repository: 'shop' }])
})

test('a repository that is only selected blocks Build until it is saved or put back', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => {
    it.repos = ['bakery', 'shop']
    it.add('int_agent', agentState({ decisions: [], proposed_mode: null }))
  })
  await page.getByRole('button', { name: 'Review and build' }).click()
  const build = page.getByRole('button', { name: 'Build', exact: true })
  const repository = page.getByLabel('Repository', { exact: true })
  await expect(build).toBeEnabled()
  await repository.selectOption('shop')
  await expect(build).toBeDisabled()
  await expect(page.getByText(/Use the repository that you selected/)).toBeVisible()
  await repository.selectOption('bakery')
  await expect(build).toBeEnabled()

  await repository.selectOption('shop')
  server.next = { status: 503, body: { message: 'The server is busy.' } }
  await page.getByRole('button', { name: 'Use this repository' }).click()
  await expect(page.getByRole('alert')).toContainText('The server is busy.')
  await expect(repository).toHaveValue('shop')
  await expect(build).toBeDisabled()
  // After a conflict, the latest draft shows its own repository and nothing waits.
  server.add('int_agent', server.state('int_agent'), 4)
  await page.getByRole('button', { name: 'Use this repository' }).click()
  await page.getByRole('button', { name: 'Show the latest draft' }).click()
  await expect(repository).toHaveValue('bakery')
  await expect(build).toBeEnabled()
  await repository.selectOption('shop')
  await expect(build).toBeDisabled()
  await page.getByRole('button', { name: 'Use this repository' }).click()
  await expect(build).toBeEnabled()
  await expect(page.getByText(/^In shop\./)).toBeVisible()
  await build.click()
  await expect(page).toHaveURL(/\/requirements/)
  expect(server.writes.at(-1)?.body).toMatchObject({ expected_revision: 5, review_digest: 'digest-5-3' })
})

test('a lost right to build closes the review and forgets what was accepted', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', agentState()))
  const agree = async () => {
    await page.getByRole('button', { name: 'Review and build' }).click()
    await expect(page.getByRole('radio', { name: /^Keep Ask/ })).not.toBeChecked()
    await page.getByRole('radio', { name: /^Keep Ask/ }).check()
  }
  for (const lost of ['confirm_documents', 'create_tasks']) {
    await agree()
    await expect(page.getByLabel('I read this decision and take it as mine')).not.toBeChecked()
    await page.getByLabel('I read this decision and take it as mine').check()
    await expect(page.getByRole('button', { name: 'Build', exact: true })).toBeEnabled()
    const rights = ['view_workspace', 'propose_documents', 'confirm_documents', 'create_tasks']
    server.capabilities = rights.filter((right) => right !== lost)
    await refreshIdentity(page)
    await expect(page.getByText(/must do the Build/)).toBeVisible()
    await expect(page.getByRole('button', { name: 'Build', exact: true })).toHaveCount(0)
    await expect(heading(page, /change an order/)).toBeVisible()
    server.capabilities = rights
    await refreshIdentity(page)
    await expect(page.getByRole('button', { name: 'Review and build' })).toBeVisible()
  }
  expect(server.writes).toEqual([])
})

test('the page follows the latest permissions and never crosses workspaces', async ({ page }) => {
  const server = await open(page, '/w/demo/start?interview=int_agent', (it) => {
    it.workspaces.push({ ...it.workspaces[0], id: 'other', name: 'Other' })
    it.role = 'contributor'
    it.add('int_agent', agentState())
  })
  await expect(heading(page, /change an order/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Review and build' })).toHaveCount(0)
  await expect(page.getByText(/must do the Build/)).toBeVisible()
  expect(server.reads.some((path) => path.endsWith('/build'))).toBe(false)

  await page.getByLabel('Or use your own words').fill('My answer')
  server.role = 'viewer'
  server.next = { status: 404, body: { error: 'workspace_not_found', message: 'The workspace was not found.' } }
  await next(page).click()
  await expect(page.getByText('You cannot run an interview here')).toBeVisible()
  await expect(next(page)).toBeHidden()
  await expect(page.getByRole('link', { name: 'Go to the board' })).toBeVisible()
  // The right comes back, and the text was never lost.
  server.role = 'contributor'
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByLabel('Or use your own words')).toHaveValue('My answer')

  // A fresh Start in another workspace shows nothing of the first one.
  await page.goto('/w/other/start')
  await expect(heading(page, 'What do you want to build?')).toBeVisible()
  await expect(page.getByText('A customer can order bread ahead.')).toHaveCount(0)
})

test('the outline stays one press away on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await open(page, '/w/demo/start?interview=int_agent', (it) => it.add('int_agent', agentState()))
  await expect(outline(page)).toBeHidden()
  const toggle = page.getByRole('button', { name: /^Your outline/ })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(outline(page)).toBeVisible()
  await expect(heading(page, /change an order/)).toBeHidden()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(375)
  await page.getByRole('button', { name: /^Back to the question/ }).click()
  await expect(heading(page, /change an order/)).toBeVisible()
})

const shots = process.env.CONVEYOR_VISUAL_CHECK_DIR
for (const [size, viewport] of Object.entries({
  phone: { width: 375, height: 812 },
  desktop: { width: 1280, height: 900 },
})) {
  test(`visual check at ${size} width`, async ({ page }) => {
    test.skip(!shots, 'Set CONVEYOR_VISUAL_CHECK_DIR to save the screenshots.')
    const directory = shots as string
    mkdirSync(directory, { recursive: true })
    await page.setViewportSize(viewport)
    const phone = size === 'phone'
    const shot = async (name: string) => {
      await page.evaluate(() => document.fonts.ready)
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(viewport.width)
      await page.screenshot({ path: join(directory, `${name}-${size}.png`), animations: 'disabled' })
    }
    const server = await open(page, '/w/demo/start')
    await expect(heading(page, 'What do you want to build?')).toBeVisible()
    await shot('01-first-question')
    await page.getByLabel('Or use your own words').fill('Customers order bread ahead.')
    await next(page).click()
    await expect(heading(page, /do first/)).toBeVisible()
    await page.getByLabel('Or use your own words').fill('A customer picks bread and a pickup day.')
    await next(page).click()
    await expect(heading(page, /How will you know/)).toBeVisible()
    await shot('02-question')
    if (phone) {
      await page.getByRole('button', { name: /^Your outline/ }).click()
      await shot('02b-outline')
      await page.getByRole('button', { name: /^Back to the question/ }).click()
    }
    await page.getByRole('radio').first().check()
    await next(page).click()
    await page.getByText('Product-only', { exact: true }).click()
    await shot('03-mode-dial')
    server.add('int_agent', agentState(), 3)
    await page.goto('/w/demo/start?interview=int_agent')
    await expect(heading(page, /change an order/)).toBeVisible()
    await shot('04-resumed')
    await page.getByLabel('Or use your own words').fill('Only before noon.')
    await page.getByRole('button', { name: 'Back', exact: true }).click()
    await expect(page.getByRole('button', { name: 'Open it' })).toBeVisible()
    await shot('04b-unsaved-answer')
    await page.getByRole('button', { name: 'Drop it' }).click()
    await page.getByRole('button', { name: 'Back', exact: true }).click()
    if (phone) await page.getByRole('button', { name: /^Your outline/ }).click()
    await outline(page).getByRole('button', { name: 'Edit: A customer can order bread ahead.' }).click()
    await shot('05-edit')
    await page.getByRole('button', { name: 'Cancel' }).click()
    await outline(page)
      .getByRole('button', { name: /^Remove: A customer can order/ })
      .click()
    await shot('06-remove')
    await page.getByRole('button', { name: 'Keep it' }).click()
    if (phone) await page.getByRole('button', { name: /^Back to the question/ }).click()
    await page.getByLabel('Or use your own words').fill('Only before noon.')
    server.next = {
      status: 409,
      body: { error: 'interview_conflict', message: 'Another client saved this interview first.' },
    }
    await next(page).click()
    await expect(page.getByRole('alert')).toBeVisible()
    await shot('07-conflict')
    await page.getByRole('button', { name: 'Show the latest draft' }).click()
    await expect(page.getByRole('region', { name: 'Text that was not saved' })).toBeVisible()
    await shot('08-latest-draft')
    await page.getByRole('button', { name: 'Review and build' }).click()
    await expect(page.getByRole('radio', { name: /^Use Auto/ })).toBeVisible()
    await shot('09-review')
    await page.getByRole('radio', { name: /^Use Auto/ }).check()
    await page.getByText('You decide this one').scrollIntoViewIfNeeded()
    await shot('10-review-decision')
    server.repos = ['bakery', 'shop']
    await page.goto('/w/demo/start?interview=int_agent')
    await page.getByLabel('Or use your own words').fill('Only before noon.')
    await page.getByRole('button', { name: 'Decision mode: Auto' }).click()
    await page.getByText('Product-only', { exact: true }).click()
    await next(page).click()
    await expect(page.getByText(/waits for your agent. It is not saved/)).toBeVisible()
    await shot('10b-text-waits')
    const waiting = server.state('int_agent')
    server.add('int_agent', { ...waiting, questions: waiting.questions.slice(0, 2) }, 8)
    await page.getByRole('button', { name: 'Show what the agent saved' }).click()
    await expect(page.getByText(/question that your agent removed/)).toBeVisible()
    await page.getByRole('button', { name: 'Drop it' }).scrollIntoViewIfNeeded()
    await shot('10b2-question-removed')
    await page.getByRole('button', { name: 'Drop it' }).click()
    await page.getByRole('button', { name: 'Review and build' }).click()
    await page.getByLabel('Repository', { exact: true }).selectOption('shop')
    await shot('10c-repository-selected')
    server.repos = []
    server.add('int_agent', agentState({ repository: '' }), 9)
    await page.goto('/w/demo/start?interview=int_agent')
    await page.getByRole('button', { name: 'Review and build' }).click()
    await expect(page.getByText('The draft names no repository.')).toBeVisible()
    await shot('11-no-repository')
    server.add(
      'int_area',
      agentState({
        existing_behavior: '',
        questions: [],
        current_question_id: null,
        requirements: [],
        decisions: [],
        proposed_mode: null,
      }),
    )
    await page.goto('/w/demo/start?interview=int_area')
    await expect(heading(page, /Let your agent read/)).toBeVisible()
    await shot('12-agent-first')
    server.build('int_agent')
    await page.goto('/w/demo/start?interview=int_agent')
    await expect(page).toHaveURL(/\/requirements/)
    await expect(page.getByText('A customer can order bread ahead.').first()).toBeVisible()
    await shot('13-requirements')
    await page.getByRole('button', { name: 'Resume interview' }).click()
    await expect(page.getByRole('link', { name: /New area/ }).first()).toBeVisible()
    await shot('14-resume-list')
  })
}
