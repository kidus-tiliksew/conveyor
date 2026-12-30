import type {
  InterviewDecision,
  InterviewDecisionMode,
  InterviewModeProposal,
  InterviewModeScope,
  InterviewProjectKind,
  InterviewQuestion,
  InterviewRequirement,
  InterviewState,
} from './types'

// The rules of the shared interview draft. Each function returns a new state
// and leaves every field that it does not name as the server sent it, because
// a save replaces the whole draft.

export const maxRequirementDepth = 12
const stateMaxBytes = 512 * 1024
const textMaxBytes = 16 * 1024

const bytes = (text: string) => new TextEncoder().encode(text).length

export function emptyInterview(kind: InterviewProjectKind, repository = ''): InterviewState {
  return {
    project_kind: kind,
    repository,
    existing_behavior: '',
    preservation_notes: [],
    questions: [],
    current_question_id: null,
    requirements: [],
    decisions: [],
    proposed_mode: null,
  }
}

/** A new ID that no list of the draft holds yet. */
export function freshId(state: InterviewState, prefix: string) {
  const used = new Set([
    ...state.questions.map((item) => item.id),
    ...state.requirements.flatMap((item) => [item.id, ...item.acceptance_criteria.map((check) => check.id)]),
    ...state.decisions.map((item) => item.id),
  ])
  for (;;) {
    const id = `${prefix}-${Math.random().toString(36).slice(2, 10)}`
    if (!used.has(id)) return id
  }
}

/** Why the server would refuse this draft for its size, or undefined. */
export function draftSizeProblem(state: InterviewState): string | undefined {
  const texts = [
    state.repository,
    state.existing_behavior,
    ...state.preservation_notes,
    ...state.questions.flatMap((item) => [item.topic, item.text, item.answer?.text ?? '']),
    ...state.requirements.flatMap((item) => [item.text, ...item.acceptance_criteria.map((check) => check.text)]),
    ...state.decisions.flatMap((item) => [
      ...Object.values(item).filter((value): value is string => typeof value === 'string'),
      ...Object.values(item.effects ?? {}),
    ]),
  ]
  if (texts.some((text) => bytes(text) > textMaxBytes)) return 'One text is too long. Keep each text under 16 KB.'
  if (state.requirements.length > 1000) return 'The outline can hold at most 1000 requirements.'
  if (state.requirements.some((item) => item.acceptance_criteria.length > 50))
    return 'A requirement can hold at most 50 checks.'
  if (state.questions.length > 500) return 'The interview can hold at most 500 questions.'
  if (state.preservation_notes.length > 200) return 'The list of behavior that must stay can hold at most 200 lines.'
  // The server stores these characters as six-character escapes and counts them so.
  const stored = JSON.stringify(state).replace(/[<>&\u2028\u2029]/g, '\\u0000')
  if (bytes(stored) > stateMaxBytes) return 'The draft is too large to save. Shorten or remove some text.'
  return undefined
}

// ---- Questions ----

// The dashboard asks only these product questions. An agent writes every other
// question. A guided question and what its answer adds share one ID, so a
// resumed draft needs no step counter.
const goalId = 'dash-goal'
const preserveId = 'dash-preserve'
const guidedId = /^dash-(?:goal|preserve|(behavior|success)-(\d+))$/

export function isGuidedQuestion(id: string) {
  return guidedId.test(id)
}

function guided(id: string, topic: string, text: string, choices: string[]): InterviewQuestion {
  return {
    id,
    topic,
    text,
    choices: choices.map((choice, index) => ({ id: `choice-${index + 1}`, text: choice })),
    status: 'pending',
    answer: null,
  }
}

export function goalQuestion(kind: InterviewProjectKind) {
  return kind === 'new'
    ? guided(goalId, 'The goal', 'What do you want to build?', [
        'A website where customers can book or buy',
        'A tool that my team uses at work',
        'An app that people use every day',
      ])
    : guided(goalId, 'The goal', 'What do you want to add or change?', [
        'People can do something new',
        'Something that works now becomes easier',
        'More people can use it',
      ])
}

function preserveQuestion() {
  return guided(preserveId, 'Behavior that must stay', 'What must stay as it is now?', [
    'Everything that people can do now must still work',
    'The information that people saved must stay',
  ])
}

function behaviorQuestion(round: number) {
  return guided(
    `dash-behavior-${round}`,
    round === 1 ? 'The first thing people can do' : `Another thing people can do (${round})`,
    round === 1 ? 'What must a person be able to do first?' : 'What else must a person be able to do?',
    ['Create an account and sign in', 'Find what they need', 'Enter information and see it in one place'],
  )
}

function successQuestion(round: number) {
  return guided(
    `dash-success-${round}`,
    round === 1 ? 'How you know it works' : `How you know it works (${round})`,
    'How will you know that this works?',
    [
      'A person can finish it without help',
      'The information is still there the next day',
      'A mistake shows a clear message',
    ],
  )
}

/** An agent runs the interview once it asked a question or drafted a requirement or a decision. */
export function isAgentLed(state: InterviewState) {
  return (
    state.questions.some((item) => !isGuidedQuestion(item.id)) ||
    state.requirements.some((item) => !item.id.startsWith('dash-')) ||
    state.decisions.length > 0
  )
}

/** The dashboard's next product question, or undefined when it has none. */
export function nextGuidedQuestion(state: InterviewState): InterviewQuestion | undefined {
  if (isAgentLed(state)) return undefined
  const asked = new Set(state.questions.map((item) => item.id))
  if (state.project_kind === 'existing') {
    // What must stay can only be asked beside what an agent found.
    if (!state.existing_behavior.trim()) return undefined
    if (!asked.has(preserveId) && state.preservation_notes.length === 0) return preserveQuestion()
  }
  if (!asked.has(goalId)) return goalQuestion(state.project_kind)
  for (const item of state.questions) {
    const [, step, round] = guidedId.exec(item.id) ?? []
    if (step === 'behavior' && !asked.has(`dash-success-${round}`) && item.status === 'answered') {
      return successQuestion(Number(round))
    }
  }
  return asked.has('dash-behavior-1') ? undefined : behaviorQuestion(1)
}

/**
 * The question to show. A pending question that the draft does not name as
 * current was set aside, so it never shows here: the agreed mode can forbid it.
 */
export function currentQuestion(state: InterviewState): InterviewQuestion | undefined {
  return state.questions.find((item) => item.id === state.current_question_id) ?? nextGuidedQuestion(state)
}

/** A question that this page can open: the current one, or one with an answer or a skip. */
export function openQuestion(state: InterviewState, id: string | undefined) {
  const current = currentQuestion(state)
  if (current?.id === id) return current
  return state.questions.find((item) => item.id === id && item.status !== 'pending')
}

export function setAsideCount(state: InterviewState) {
  return state.questions.filter((item) => item.status === 'pending' && item.id !== state.current_question_id).length
}

export function answerText(question: InterviewQuestion) {
  if (!question.answer) return ''
  return question.answer.text ?? question.choices.find((item) => item.id === question.answer?.choice_id)?.text ?? ''
}

export type AnswerInput = { choiceId: string } | { text: string } | 'skip'

/** Records an answer or a skip, updates the outline, and moves to the next question. */
export function answerQuestion(state: InterviewState, asked: InterviewQuestion, input: AnswerInput): InterviewState {
  const before = state.questions.find((item) => item.id === asked.id)
  const answered: InterviewQuestion = {
    ...(before ?? asked),
    status: input === 'skip' ? 'skipped' : 'answered',
    answer:
      input === 'skip'
        ? null
        : 'choiceId' in input
          ? { choice_id: input.choiceId, text: null }
          : { choice_id: null, text: input.text.trim() },
  }
  const next: InterviewState = {
    ...state,
    questions: before
      ? state.questions.map((item) => (item.id === asked.id ? answered : item))
      : [...state.questions, answered],
  }
  const mapped = isGuidedQuestion(asked.id)
    ? mapGuidedAnswer(next, asked.id, before ? answerText(before) : '', answerText(answered))
    : next
  // A change to an earlier answer leaves the waiting question alone.
  if (state.current_question_id !== null && state.current_question_id !== asked.id) return mapped
  return withNextQuestion({ ...mapped, current_question_id: null })
}

function withNextQuestion(state: InterviewState): InterviewState {
  const question = nextGuidedQuestion(state)
  if (!question) return state
  return { ...state, questions: [...state.questions, question], current_question_id: question.id }
}

export function addBehaviorQuestion(state: InterviewState): InterviewState {
  const rounds = state.questions.map((item) => Number(/^dash-behavior-(\d+)$/.exec(item.id)?.[1] ?? 0))
  const question = behaviorQuestion(Math.max(0, ...rounds) + 1)
  return { ...state, questions: [...state.questions, question], current_question_id: question.id }
}

// Only the person's own words enter the outline. A text that somebody edited
// after the first answer stays, so a later answer never erases that edit.
function mapGuidedAnswer(state: InterviewState, id: string, before: string, after: string): InterviewState {
  if (id === preserveId) {
    const kept = state.preservation_notes.filter((note) => note !== before)
    if (!after) return { ...state, preservation_notes: kept }
    const at = state.preservation_notes.indexOf(before)
    if (before && at < 0) return state
    const notes = [...kept]
    notes.splice(at < 0 ? notes.length : at, 0, after)
    return { ...state, preservation_notes: notes }
  }
  const round = /^dash-success-(\d+)$/.exec(id)?.[1]
  const holder =
    round === undefined
      ? undefined
      : (state.requirements.find((item) => item.acceptance_criteria.some((check) => check.id === id)) ??
        state.requirements.find((item) => item.id === `dash-behavior-${round}`) ??
        state.requirements.find((item) => item.id === goalId))
  if (holder) {
    const existing = holder.acceptance_criteria.find((check) => check.id === id)
    if (before && existing?.text !== before) return state
    const checks = !after
      ? holder.acceptance_criteria.filter((check) => check.id !== id)
      : existing
        ? holder.acceptance_criteria.map((check) => (check.id === id ? { ...check, text: after } : check))
        : [...holder.acceptance_criteria, { id, text: after }]
    return replaceRequirement(state, { ...holder, acceptance_criteria: checks })
  }
  // Without a requirement to hold it, a check stays only in the answers.
  if (round !== undefined) return state
  const existing = state.requirements.find((item) => item.id === id)
  if (before) {
    // The person removed or rewrote this entry, and that later act stands.
    if (existing?.text !== before) return state
    if (after) return replaceRequirement(state, { ...existing, text: after })
    const used =
      existing.acceptance_criteria.length > 0 ||
      state.requirements.some((item) => item.parent_id === id) ||
      state.decisions.some((item) => item.requirement_ids.includes(id))
    return used ? state : { ...state, requirements: state.requirements.filter((item) => item.id !== id) }
  }
  if (!after || existing) return state
  const parent = id !== goalId && state.requirements.some((item) => item.id === goalId) ? goalId : null
  return {
    ...state,
    requirements: [...state.requirements, { id, parent_id: parent, text: after, acceptance_criteria: [] }],
  }
}

// ---- Outline ----

export type RequirementNode = { item: InterviewRequirement; depth: number; children: RequirementNode[] }

export function requirementNodes(requirements: InterviewRequirement[]): RequirementNode[] {
  const below = (parent: string | null, depth: number): RequirementNode[] =>
    depth > maxRequirementDepth
      ? []
      : requirements
          .filter((item) => item.parent_id === parent)
          .map((item) => ({ item, depth, children: below(item.id, depth + 1) }))
  return below(null, 1)
}

export function replaceRequirement(state: InterviewState, changed: InterviewRequirement): InterviewState {
  return { ...state, requirements: state.requirements.map((item) => (item.id === changed.id ? changed : item)) }
}

export function replaceDecision(state: InterviewState, changed: InterviewDecision): InterviewState {
  return { ...state, decisions: state.decisions.map((item) => (item.id === changed.id ? changed : item)) }
}

export type RemovalPlan = { requirements: InterviewRequirement[]; decisions: InterviewDecision[] }

/** Everything that the removal of one requirement touches. */
export function removalPlan(state: InterviewState, id: string): RemovalPlan {
  const removed = new Set([id])
  // A child can stand before its parent in the list, so repeat until no more join.
  for (let size = 0; size !== removed.size; ) {
    size = removed.size
    for (const item of state.requirements) if (item.parent_id && removed.has(item.parent_id)) removed.add(item.id)
  }
  return {
    requirements: state.requirements.filter((item) => removed.has(item.id)),
    decisions: state.decisions.filter((item) => item.requirement_ids.some((link) => removed.has(link))),
  }
}

export type LinkChoice = 'unlink' | 'remove'

/** Applies a removal. Undefined means that a linked decision still has no choice. */
export function removeRequirement(
  state: InterviewState,
  id: string,
  choices: Record<string, LinkChoice | undefined>,
): InterviewState | undefined {
  const plan = removalPlan(state, id)
  // An ID can equal the name of a built-in object property, so only an exact choice counts.
  if (plan.decisions.some((item) => choices[item.id] !== 'unlink' && choices[item.id] !== 'remove')) return undefined
  const removed = new Set(plan.requirements.map((item) => item.id))
  const linked = new Set(plan.decisions.map((item) => item.id))
  return {
    ...state,
    requirements: state.requirements.filter((item) => !removed.has(item.id)),
    decisions: state.decisions.flatMap((item) => {
      if (!linked.has(item.id)) return [item]
      if (choices[item.id] === 'remove') return []
      return [{ ...item, requirement_ids: item.requirement_ids.filter((link) => !removed.has(link)) }]
    }),
  }
}

export function outlineCounts(state: InterviewState) {
  const checks = state.requirements.reduce((sum, item) => sum + item.acceptance_criteria.length, 0)
  return [
    counted(state.requirements.length, 'requirement'),
    counted(checks, 'check'),
    ...(state.decisions.length ? [counted(state.decisions.length, 'decision')] : []),
  ].join(', ')
}

export function counted(count: number, noun: string) {
  return `${count} ${noun}${count === 1 ? '' : 's'}`
}

// ---- Decision mode ----

export const modeLabels: Record<InterviewDecisionMode, string> = {
  ask: 'Ask',
  auto: 'Auto',
  product_only: 'Product-only',
}

// How many kinds of engineering question a mode permits. Without a mode, an
// agent can ask only about the product and safety, as in Product-only.
const modeReach: Record<InterviewDecisionMode, number> = { ask: 2, auto: 1, product_only: 0 }

export function modeScope(state: InterviewState): InterviewModeScope {
  return state.proposed_mode?.scope ?? (state.project_kind === 'new' ? 'workspace' : 'crate')
}

export function scopeText(scope: InterviewModeScope) {
  return scope === 'workspace' ? 'the whole workspace' : 'the crate that this interview leads to'
}

/**
 * Saves a mode proposal. When the new mode permits fewer questions, a waiting
 * question that an agent wrote is set aside, because only the agent can tell if
 * the mode still permits it.
 */
export function proposeMode(state: InterviewState, mode: InterviewDecisionMode): InterviewState {
  const proposal: InterviewModeProposal = { mode, scope: modeScope(state) }
  const before = state.proposed_mode ? modeReach[state.proposed_mode.mode] : 0
  const waiting = state.current_question_id
  const setAside = modeReach[mode] < before && waiting !== null && !isGuidedQuestion(waiting)
  return { ...state, proposed_mode: proposal, current_question_id: setAside ? null : waiting }
}

const modePrompts: Record<InterviewDecisionMode, string> = {
  ask: 'The agreed decision mode is Ask. You can ask product, safety, and technical questions.',
  auto: 'The agreed decision mode is Auto. Ask product, safety, and architecture questions. Do not ask about routine engineering choices.',
  product_only:
    'The agreed decision mode is Product-only. Ask only product and safety questions. Never ask a stack, schema, or architecture question.',
}

/** What a person gives to their agent. It names the draft and holds no text from it. */
export function handoffText(origin: string, workspace: string, id: string, state: InterviewState) {
  const lines = [
    `Continue the Conveyor requirement interview ${id} in workspace ${workspace} on ${origin}.`,
    'Read it with get_interview first. Save each change to the same interview with save_interview, and do not create another one.',
  ]
  if (state.project_kind === 'existing' && !state.existing_behavior.trim()) {
    lines.push(
      'Read the attached repository before you ask anything, and change nothing in it. Save a short summary of what it does now in existing_behavior. Then ask me what must stay.',
    )
  }
  lines.push(
    'Ask me one question at a time in plain words, with suggested choices. Accept my own words or a skip.',
    state.proposed_mode
      ? modePrompts[state.proposed_mode.mode]
      : 'No decision mode is agreed. Ask only product and safety questions until I choose Ask, Auto, or Product-only.',
    'Only draft. Do not confirm a document, set a mode, or start the Build.',
  )
  return lines.join('\n')
}

/** The first line of a text, short enough for a list. */
export function interviewLine(text: string) {
  const line = text.trim().split(/\r?\n/, 1)[0]
  const letters = [...line]
  return letters.length > 100 ? `${letters.slice(0, 99).join('')}…` : line
}
