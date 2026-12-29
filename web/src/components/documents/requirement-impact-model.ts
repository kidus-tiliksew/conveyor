import { parseDocument } from 'yaml'
import type { Decision, RequirementInsightDocuments, RequirementStatement, RequirementVersion } from '../../lib/types'
import { decisionNumber } from '../decisions/decision-model'

// What an edit of a confirmed requirement can touch. Everything here compares
// two texts and reads associations that the server already served. It is advice
// for the person who decides, and it files nothing.

export type RequirementText = Pick<RequirementVersion, 'content'> & Partial<Pick<RequirementVersion, 'statements'>>

export interface ItemChange {
  id: string
  kind: 'added' | 'changed' | 'removed'
}

const fold = (text: string) => text.replace(/\s+/g, ' ').trim()

const requirementFence = '```conveyor:requirements'

// The same exact fence lines that the server looks for.
function requirementBlocks(content: string) {
  const lines = content.replace(/\r\n/g, '\n').split('\n')
  const blocks: string[] = []
  for (let index = 0; index < lines.length; index++) {
    if (lines[index] !== requirementFence) continue
    const end = lines.indexOf('```', index + 1)
    if (end < 0) break
    blocks.push(lines.slice(index + 1, end).join('\n'))
    index = end
  }
  return blocks
}
type Fields = Record<string, unknown>

// A record that holds only the named fields, or undefined. A field that this
// code does not know could change the meaning, so the text then counts as
// unreadable.
function record(value: unknown, known: string[]): Fields | undefined {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return undefined
  return Object.keys(value).every((key) => known.includes(key)) ? (value as Fields) : undefined
}

const isText = (value: unknown): value is string => typeof value === 'string'

// The statements of a draft that nobody sent yet, or undefined when this code
// cannot read them. YAML has many spellings of one value, so a YAML parser
// reads it. Every scalar stays text, as the server stores it.
function draftStatements(block: string): RequirementStatement[] | undefined {
  let list: unknown
  try {
    const document = parseDocument(block, { schema: 'failsafe' })
    if (document.errors.length > 0) return undefined
    list = document.toJS()
  } catch {
    return undefined
  }
  if (!Array.isArray(list)) return undefined
  const statements: RequirementStatement[] = []
  for (const entry of list) {
    const statement = record(entry, ['id', 'statement', 'user_story', 'acceptance_criteria'])
    if (!statement || !isText(statement.id) || !/^REQ-\d+$/.test(statement.id) || !isText(statement.statement))
      return undefined
    const read: RequirementStatement = { id: statement.id, statement: statement.statement }
    if ('user_story' in statement) {
      const story = record(statement.user_story, ['as_a', 'i_want', 'so_that'])
      if (!story || !isText(story.as_a) || !isText(story.i_want) || !isText(story.so_that)) return undefined
      read.user_story = { as_a: story.as_a, i_want: story.i_want, so_that: story.so_that }
    }
    if ('acceptance_criteria' in statement) {
      if (!Array.isArray(statement.acceptance_criteria)) return undefined
      read.acceptance_criteria = []
      for (const item of statement.acceptance_criteria) {
        const criterion = record(item, ['id', 'statement'])
        if (!criterion || !isText(criterion.id) || !/^AC-\d+\.\d+$/.test(criterion.id) || !isText(criterion.statement))
          return undefined
        read.acceptance_criteria.push({ id: criterion.id, statement: criterion.statement })
      }
    }
    statements.push(read)
  }
  return statements
}

// The server's own reading of a stored version always wins. Only a draft, or a
// stored text that came without its statements, is read here.
function statementsOf({ content, statements }: RequirementText): RequirementStatement[] | undefined {
  if (statements?.length) return statements
  const blocks = requirementBlocks(content)
  if (blocks.length === 1) return draftStatements(blocks[0])
  // A text without a block has no statements. A block that is misspelled, not
  // closed, or repeated is a block that nobody can read yet.
  return blocks.length === 0 && !content.includes('conveyor:requirements') ? [] : undefined
}

function itemsOf(text: RequirementText): Map<string, string> | undefined {
  const statements = statementsOf(text)
  if (!statements) return undefined
  const items = statements.flatMap((statement) => [
    [
      statement.id,
      // The separator keeps words that move between two fields a change.
      [
        statement.statement,
        statement.user_story?.as_a ?? '',
        statement.user_story?.i_want ?? '',
        statement.user_story?.so_that ?? '',
      ]
        .map(fold)
        .join('\n'),
    ] as const,
    ...(statement.acceptance_criteria ?? []).map((criterion) => [criterion.id, fold(criterion.statement)] as const),
  ])
  const byId = new Map(items)
  // A repeated ID would hide one of its texts.
  return byId.size === items.length ? byId : undefined
}

/** The statements and criteria that differ, matched by ID, or undefined when one text cannot be read. */
export function itemChanges(before: RequirementText, after: RequirementText): ItemChange[] | undefined {
  const old = itemsOf(before)
  const next = itemsOf(after)
  if (!old || !next) return undefined
  return [
    ...[...next].flatMap(([id, text]): ItemChange[] =>
      !old.has(id) ? [{ id, kind: 'added' }] : old.get(id) !== text ? [{ id, kind: 'changed' }] : [],
    ),
    ...[...old.keys()].filter((id) => !next.has(id)).map((id): ItemChange => ({ id, kind: 'removed' })),
  ]
}

// A whole decision ID, so DEC-1 never matches inside DEC-12.
export function citedDecisions(content: string) {
  return new Set([...content.matchAll(/(?<![\w-])DEC-\d+(?!\w)/g)].map(([id]) => id))
}

export interface AffectedDecision {
  id: string
  summary?: string
  waits: boolean
  reasons: string[]
  // Only a task connects it to this requirement.
  possible: boolean
}

export interface ProposedWork {
  key: string
  text: string
  taskIds: string[]
}

export interface RequirementImpact {
  changes: ItemChange[]
  // One of the texts could not be read, so changes can be missing.
  unreadable: boolean
  // The text outside the statements and criteria differs.
  textOnly: boolean
  decisions: AffectedDecision[]
  work: ProposedWork[]
}

const count = (total: number, one: string) => `${total} ${one}${total === 1 ? '' : 's'}`

export function requirementImpact(
  requirementId: string,
  before: RequirementText,
  after: RequirementText,
  documents: RequirementInsightDocuments | undefined,
  decisions: readonly Decision[] | undefined,
  summaryOf: (decision: Decision) => string,
): RequirementImpact {
  const compared = itemChanges(before, after)
  const changes = compared ?? []
  const oldCitations = citedDecisions(before.content)
  const newCitations = citedDecisions(after.content)
  const records = new Map((decisions ?? []).map((decision) => [decision.id, decision]))
  const served = new Map((documents?.decisions ?? []).map((decision) => [decision.id, decision]))

  const affected = [...new Set([...oldCitations, ...newCitations, ...served.keys(), ...records.keys()])]
    .flatMap((id): AffectedDecision[] => {
      const record = records.get(id)
      const association = served.get(id)
      const status = record?.status ?? association?.status
      const cited = oldCitations.has(id) || newCitations.has(id)
      // A decision that no longer applies matters only when a text names it.
      if (!cited && status !== 'confirmed' && status !== 'proposed') return []
      const direct = [
        record?.requirement_ids?.includes(requirementId) && 'It governs this requirement.',
        association?.names_requirement && 'It names this requirement.',
        oldCitations.has(id) && newCitations.has(id) && 'Both versions cite it.',
        oldCitations.has(id) && !newCitations.has(id) && 'The new text no longer cites it.',
        !oldCitations.has(id) && newCitations.has(id) && 'The new text starts to cite it.',
        cited && status === 'superseded' && 'Another decision replaced it.',
        cited && status === 'dismissed' && 'A person dismissed it.',
        cited && decisions && !status && 'No decision has this ID.',
      ].filter((reason): reason is string => Boolean(reason))
      const tasks = association?.citing_task_ids?.length ?? 0
      if (direct.length === 0 && tasks === 0) return []
      return [
        {
          id,
          summary: record ? summaryOf(record) : association?.statement,
          waits: status === 'proposed',
          reasons:
            direct.length > 0
              ? direct
              : [`${count(tasks, 'task')} for this requirement cite${tasks === 1 ? 's' : ''} it.`],
          possible: direct.length === 0,
        },
      ]
    })
    .sort(
      (left, right) =>
        Number(left.possible) - Number(right.possible) || decisionNumber(left.id) - decisionNumber(right.id),
    )

  const citing = new Map((documents?.acceptance_criteria ?? []).map((item) => [item.id, item.citing_task_ids ?? []]))
  const inForce = affected.filter((decision) => !decision.possible).map((decision) => decision.id)
  const work = changes.map(({ id, kind }): ProposedWork => {
    const criterion = id.startsWith('AC-')
    const text =
      kind === 'added'
        ? `Add the behavior${criterion ? ' and tests' : ''} for the new ${criterion ? 'criterion' : 'statement'} ${id}.`
        : kind === 'changed'
          ? `Update the behavior${criterion ? ' and tests' : ''} for the changed ${criterion ? 'criterion' : 'statement'} ${id}.`
          : `Decide what happens to the behavior${criterion ? ' and tests' : ''} of the removed ${criterion ? 'criterion' : 'statement'} ${id}.${
              inForce.length > 0 ? ` Check ${inForce.join(', ')} against its removal.` : ''
            }`
    return { key: `${kind}:${id}`, text, taskIds: citing.get(id) ?? [] }
  })
  for (const id of oldCitations)
    if (!newCitations.has(id))
      work.push({ key: `uncited:${id}`, text: `Check if ${id} still applies to this requirement.`, taskIds: [] })
  for (const id of newCitations)
    if (!oldCitations.has(id)) work.push({ key: `cited:${id}`, text: `Check the behavior against ${id}.`, taskIds: [] })

  return {
    changes,
    unreadable: !compared,
    textOnly: changes.length === 0 && before.content !== after.content,
    decisions: affected,
    work,
  }
}
