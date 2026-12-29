import type { Decision, RequirementInsightDocuments, RequirementVersion } from '../../lib/types'
import { decisionNumber } from '../decisions/decision-model'

// What an edit of a confirmed requirement can touch. Everything here compares
// two texts and reads associations that the server already served. It is advice
// for the person who decides, and it files nothing.

export type RequirementText = Pick<RequirementVersion, 'content'> & Partial<Pick<RequirementVersion, 'statements'>>

export interface ItemChange {
  id: string
  kind: 'added' | 'changed' | 'removed'
}

interface Item {
  id: string
  text: string
}

const requirementBlock = /```conveyor:requirements[^\n]*\n([\s\S]*?)(?:\n```|$)/

const fold = (text: string) => text.replace(/\s+/g, ' ').trim()

// One YAML value as the words a person reads. Quotes and folding are
// spelling, so a value that only changed those did not change.
function scalar(lines: string[]) {
  const text = fold(lines.join(' ').replace(/^\s*[>|][+-]?\s/, ''))
  if (text.length > 1 && text.startsWith('"') && text.endsWith('"'))
    return fold(
      text
        .slice(1, -1)
        .replace(/\\n/g, ' ')
        .replace(/\\(["\\])/g, '$1'),
    )
  if (text.length > 1 && text.startsWith("'") && text.endsWith("'")) return text.slice(1, -1).replace(/''/g, "'")
  return text
}

const valueKeys = ['statement', 'as_a', 'i_want', 'so_that']

// The statements and criteria of a draft, which only the server can judge.
// Until then this reads the fixed shape that the editor shows: one ID line per
// item, and its values below it.
function draftItems(block: string): Item[] {
  const items: Item[] = []
  let values: string[][] = []
  const finish = () => {
    const item = items.at(-1)
    if (item) item.text = fold(values.map(scalar).join(' '))
    values = []
  }
  for (const line of block.split('\n')) {
    const id = /^\s*-\s+id:\s*["']?([A-Za-z]+-[\w.]+)["']?\s*$/.exec(line)
    if (id) {
      finish()
      items.push({ id: id[1], text: '' })
      continue
    }
    const key = /^\s*(?:-\s+)?([a-z_]+):(?:\s+(.*))?$/.exec(line)
    if (key && valueKeys.includes(key[1])) values.push([key[2] ?? ''])
    else if (key && (key[1] === 'user_story' || key[1] === 'acceptance_criteria')) continue
    else values.at(-1)?.push(line)
  }
  finish()
  return items
}

function itemsOf({ content, statements }: RequirementText): Item[] {
  const block = requirementBlock.exec(content)
  if (block) return draftItems(block[1])
  return (statements ?? []).flatMap((statement) => [
    {
      id: statement.id,
      text: fold(
        [
          statement.statement,
          statement.user_story?.as_a,
          statement.user_story?.i_want,
          statement.user_story?.so_that,
        ].join(' '),
      ),
    },
    ...(statement.acceptance_criteria ?? []).map(({ id, statement: text }) => ({ id, text: fold(text) })),
  ])
}

/** The statements and criteria that differ, matched by their own IDs. */
export function itemChanges(before: RequirementText, after: RequirementText): ItemChange[] {
  const old = new Map(itemsOf(before).map((item) => [item.id, item.text]))
  const next = new Map(itemsOf(after).map((item) => [item.id, item.text]))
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
  const changes = itemChanges(before, after)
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

  return { changes, textOnly: changes.length === 0 && before.content !== after.content, decisions: affected, work }
}
