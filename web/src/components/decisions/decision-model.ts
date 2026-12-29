import type { Decision, DecisionCitation, DecisionParty, DecisionSupersessionSweepEntry } from '../../lib/types'

// Pure derivations behind the Decisions surface and the decision page
// (component-web-decision-surfaces). Every value comes from the workspace's
// decision list and its decision citations; nothing here reads the server.

export type DecisionFilter = 'in_force' | 'superseded' | 'dismissed' | 'all'

export const decisionFilters: ReadonlyArray<{ value: DecisionFilter; label: string }> = [
  { value: 'in_force', label: 'In force' },
  { value: 'superseded', label: 'Superseded' },
  { value: 'dismissed', label: 'Dismissed' },
  { value: 'all', label: 'All' },
]

const filterStatus: Record<Exclude<DecisionFilter, 'all'>, Decision['status']> = {
  in_force: 'confirmed',
  superseded: 'superseded',
  dismissed: 'dismissed',
}

// The numeric part of `DEC-n`; an ID without one sorts last.
export function decisionNumber(id: string) {
  const match = /^DEC-(\d+)$/i.exec(id)
  return match ? Number(match[1]) : -1
}

// Highest DEC-n first (req-document-operating-surfaces AC-7.1).
export function sortDecisions(decisions: readonly Decision[]) {
  return [...decisions].sort(
    (left, right) => decisionNumber(right.id) - decisionNumber(left.id) || left.id.localeCompare(right.id),
  )
}

export function inFilter(decision: Decision, filter: DecisionFilter) {
  return filter === 'all' || decision.status === filterStatus[filter]
}

// Case-insensitive containment in the DEC-n, statement, context, summary, or
// one of the requirements, repositories, and paths that the decision governs.
export function matchesSearch(decision: Decision, query: string) {
  const needle = query.trim().toLocaleLowerCase()
  if (!needle) return true
  return [
    decision.id,
    decision.statement,
    decision.context,
    decision.summary,
    ...(decision.requirement_ids ?? []),
    ...(decision.governs ?? []).flatMap((scope) => [scope.repository, ...(scope.paths ?? [])]),
  ].some((field) => (field ?? '').toLocaleLowerCase().includes(needle))
}

// An older record names no author, and a person wrote every one of them. The
// origin says where a decision was written, never who wrote it.
export function decisionAuthor(decision: Decision): DecisionParty {
  return decision.author_kind || 'human'
}

export function decisionOwner(decision: Decision): DecisionParty {
  return decision.owner_kind || decisionAuthor(decision)
}

export function decisionLifecycle(decision: Decision): NonNullable<Decision['lifecycle']> {
  if (decision.lifecycle) return decision.lifecycle
  if (decision.status === 'proposed') return 'pending'
  return decision.status === 'confirmed' ? 'active' : 'lapsed'
}

// A factory decision that waits for its own task to merge. Nobody confirms it
// in the Inbox.
export function waitsForMerge(decision: Decision) {
  return decisionAuthor(decision) === 'factory' && decision.status === 'proposed'
}

export function canBeAdopted(decision: Decision) {
  return (
    decisionAuthor(decision) === 'factory' &&
    decisionOwner(decision) === 'factory' &&
    decisionLifecycle(decision) !== 'lapsed'
  )
}

export interface DecisionScopeItem {
  repository?: string
  value: string
}

// Each requirement and each path glob that the decision governs, in the order
// the server serves them.
export function decisionScope(decision: Decision): DecisionScopeItem[] {
  return [
    ...(decision.requirement_ids ?? []).map((value) => ({ value })),
    ...(decision.governs ?? []).flatMap((scope) =>
      (scope.paths ?? []).map((value) => ({ repository: scope.repository, value })),
    ),
  ]
}

// The author's plain summary, or undefined. The server fills a missing summary
// with the start of the statement, and that text is no summary: the opening
// paragraph reads better.
export function writtenSummary(decision: Decision): string | undefined {
  const summary = decision.summary?.trim()
  if (!summary) return undefined
  const statement = decision.statement.trim().split(/\s+/).join(' ')
  return statement.startsWith(summary.replace(/…$/, '')) ? undefined : summary
}

export function openSweepEntries(decision: Decision): DecisionSupersessionSweepEntry[] {
  return (decision.sweep?.entries ?? []).filter((entry) => entry.status === 'open')
}

const fenceOpening = /^ {0,3}(`{3,}|~{3,})/

// The fence the first line of text opens, or null. A backtick fence's info
// string holds no backtick, so a line such as ```` ```code``` ```` is an
// inline span.
function openingFence(text: string) {
  const line = text.split('\n', 1)[0]
  const match = fenceOpening.exec(line)
  if (!match || (match[1][0] === '`' && line.slice(match[0].length).includes('`'))) return null
  return match[1]
}
// A line that starts another Markdown block: a blank line, a list item, a
// heading, a block quote, or a code fence. An inline code span never
// continues past one.
const blockStart = /^\n[ \t]*(?:\n|[-*+][ \t]|\d{1,9}[.)][ \t]|#{1,6}(?:[ \t]|\n|$)|>|`{3}|~{3})/

// The [start, end) offsets of every fenced code block in Markdown text. A
// block runs from its opening fence line to the end of its closing fence
// line, or to the end of the text when it is never closed.
function fencedBlockRanges(text: string): Array<[number, number]> {
  const ranges: Array<[number, number]> = []
  let open: { start: number; fence: string } | null = null
  let offset = 0
  for (const line of text.split('\n')) {
    const lineEnd = offset + line.length
    if (open) {
      const close = new RegExp(`^ {0,3}${open.fence[0] === '`' ? '`' : '~'}{${open.fence.length},}[ \\t]*$`)
      if (close.test(line)) {
        ranges.push([open.start, lineEnd])
        open = null
      }
    } else {
      const fence = openingFence(line)
      if (fence) open = { start: offset, fence }
    }
    offset = lineEnd + 1
  }
  if (open) ranges.push([open.start, text.length])
  return ranges
}

// The [start, end) offsets of every code construct in Markdown text: each
// fenced code block, and each inline code span found the way CommonMark finds
// them. A backtick run opens a span that the next run of exactly the same
// length in the same block closes, an unclosed run stays literal, and a
// backslash escapes a backtick only outside a span. Clause and row splitting
// skip every offset inside a range, so a split never cuts code in half
// (component-web-document-surfaces invariant 29).
export function codeSpanRanges(text: string): Array<[number, number]> {
  const fences = fencedBlockRanges(text)
  const ranges: Array<[number, number]> = [...fences]
  const fenceAt = (offset: number) => fences.find(([start]) => start === offset)
  const runLength = (from: number) => {
    let end = from
    while (text[end] === '`') end++
    return end - from
  }
  let index = 0
  while (index < text.length) {
    const fence = fenceAt(index)
    if (fence) {
      index = fence[1]
      continue
    }
    if (text[index] === '\\' && text[index + 1] === '`') {
      index += 2
      continue
    }
    if (text[index] !== '`') {
      index++
      continue
    }
    const length = runLength(index)
    let close = index + length
    let closed = -1
    while (close < text.length) {
      if (text[close] === '\n' && blockStart.test(text.slice(close, close + 64))) break
      if (text[close] !== '`') {
        close++
        continue
      }
      const candidate = runLength(close)
      if (candidate === length) {
        closed = close
        break
      }
      close += candidate
    }
    if (closed < 0) {
      index += length
      continue
    }
    ranges.push([index, closed + length])
    index = closed + length
  }
  return ranges.sort(([left], [right]) => left - right)
}

function insideCodeSpan(ranges: ReadonlyArray<[number, number]>, offset: number) {
  return ranges.some(([start, end]) => offset >= start && offset < end)
}

// Splits text at each match of a global pattern that starts outside every
// code range. The matched separator is dropped.
function splitOutsideCode(text: string, separator: RegExp): string[] {
  const ranges = codeSpanRanges(text)
  const pieces: string[] = []
  let start = 0
  for (const match of text.matchAll(separator)) {
    const at = match.index ?? 0
    if (insideCodeSpan(ranges, at)) continue
    pieces.push(text.slice(start, at))
    start = at + match[0].length
  }
  pieces.push(text.slice(start))
  return pieces
}

// Whether text holds a colon outside its code.
function hasProseColon(text: string) {
  const ranges = codeSpanRanges(text)
  for (let index = text.indexOf(':'); index >= 0; index = text.indexOf(':', index + 1)) {
    if (!insideCodeSpan(ranges, index)) return true
  }
  return false
}

// A statement splits into clauses only when it begins with `(1) ` and every
// clause marker after it continues the sequence `(2) `, `(3) `, … in order.
// Anything else renders as one paragraph (AC-8.2). Splitting reads the stored
// Markdown source before rendering, and a marker inside a code span is code,
// not a clause marker.
export function statementClauses(statement: string): string[] | null {
  if (!statement.startsWith('(1) ')) return null
  const ranges = codeSpanRanges(statement)
  const markers = [...statement.matchAll(/(^|\s)\((\d+)\) /g)].filter(
    (marker) => !insideCodeSpan(ranges, (marker.index ?? 0) + marker[1].length),
  )
  if (markers.length < 2) return null
  if (markers.some((marker, index) => Number(marker[2]) !== index + 1)) return null
  return markers.map((marker, index) => {
    const start = (marker.index ?? 0) + marker[0].length
    const end = index + 1 < markers.length ? (markers[index + 1].index ?? statement.length) : statement.length
    return statement.slice(start, end).trim()
  })
}

const listItemLine = /^\s*(?:[0-9]+[.)]|[-*+])\s/

// The short text a heading or list row shows for a decision. A decision opens
// with a summary and then lists its rules, and a title that runs the rules
// together is unreadable. The summary is clause (1) of a clause-numbered
// statement, or else the paragraph before the first blank line or list item.
// A statement that opens with a list has no summary, so its whole text stays.
export function decisionHeadline(statement: string): string {
  const firstClause = statementClauses(statement)?.[0]
  if (firstClause) return firstClause
  const trimmed = statement.trim()
  const lines = trimmed.split('\n')
  const end = lines.findIndex((line) => !line.trim() || listItemLine.test(line))
  if (end === 0) return trimmed
  return (end < 0 ? lines : lines.slice(0, end)).map((line) => line.trim()).join(' ')
}

// One row per rejected alternative. The record holds prose that names each
// alternative before a colon, so a row starts at each line and at each
// sentence holding a colon; a sentence without one continues the row before
// it. Prose without any colon keeps one row per line. Line breaks, sentence
// ends, and colons inside code do not count, so a row never cuts code in
// half, and a fenced code block stays whole in the row before it.
export function alternativeRows(text: string): string[] {
  const lines = splitOutsideCode(text, /\n+/g)
    .map((line) => line.trim())
    .filter(Boolean)
  const colons = lines.some(hasProseColon)
  const rows: string[] = []
  for (const line of lines) {
    if (rows.length > 0 && openingFence(line)) {
      rows[rows.length - 1] = `${rows[rows.length - 1]}\n${line}`
      continue
    }
    if (!colons) {
      rows.push(line)
      continue
    }
    splitOutsideCode(line, /(?<=\.)\s+(?=[A-Z`"'])/g).forEach((sentence, index) => {
      if (index === 0 || hasProseColon(sentence)) rows.push(sentence)
      else rows[rows.length - 1] = `${rows[rows.length - 1]} ${sentence}`
    })
  }
  return rows
}

// The supersession chain through `supersedes` and `superseded_by`, oldest
// first (AC-8.3). A decision the list lacks ends the walk, and a repeated ID
// stops it, so a malformed chain still renders.
export function supersessionChain(decision: Decision, byId: ReadonlyMap<string, Decision>): Decision[] {
  const seen = new Set([decision.id])
  const older: Decision[] = []
  let cursor = decision.supersedes ? byId.get(decision.supersedes) : undefined
  while (cursor && !seen.has(cursor.id)) {
    seen.add(cursor.id)
    older.unshift(cursor)
    cursor = cursor.supersedes ? byId.get(cursor.supersedes) : undefined
  }
  const newer: Decision[] = []
  cursor = decision.superseded_by ? byId.get(decision.superseded_by) : undefined
  while (cursor && !seen.has(cursor.id)) {
    seen.add(cursor.id)
    newer.push(cursor)
    cursor = cursor.superseded_by ? byId.get(cursor.superseded_by) : undefined
  }
  return [...older, decision, ...newer]
}

// Citations grouped by decision ID, from the one workspace citations read.
export function citationsByDecision(citations: readonly DecisionCitation[]) {
  const grouped = new Map<string, DecisionCitation[]>()
  for (const citation of citations) {
    const list = grouped.get(citation.decision_id) ?? []
    list.push(citation)
    grouped.set(citation.decision_id, list)
  }
  return grouped
}

// A stored zero time (`0001-01-01T00:00:00Z`) means the event never happened.
export function recordedTime(value?: string) {
  if (!value) return undefined
  const time = Date.parse(value)
  return Number.isNaN(time) || time <= 0 ? undefined : value
}

// The date a row and the page header show: confirmation for an in-force or
// superseded decision, dismissal for a dismissed one, proposal otherwise.
export function decisionDate(decision: Decision) {
  if (decision.status === 'dismissed') return recordedTime(decision.dismissed_at) ?? decision.created_at
  if (decision.status === 'proposed') return decision.created_at
  return recordedTime(decision.confirmed_at) ?? decision.created_at
}

export function findDecision(decisions: readonly Decision[], id: string) {
  return (
    decisions.find((decision) => decision.id === id) ??
    decisions.find((decision) => decision.id.toLowerCase() === id.toLowerCase())
  )
}

export function formatDecisionDate(value: string) {
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' }).format(new Date(value))
}

// The Decisions surface's address: the filter (In force when absent), the
// search text, and whether the list is narrowed to the decisions that hold an
// open flag (AC-7.2 to AC-7.4).
export interface DecisionsSearch {
  filter?: DecisionFilter
  q?: string
  flagged?: boolean
}

export function validateDecisionsSearch(search: Record<string, unknown>): DecisionsSearch {
  const filter = decisionFilters.find((option) => option.value === search.filter)?.value
  return {
    filter: filter === 'in_force' ? undefined : filter,
    q: typeof search.q === 'string' && search.q ? search.q : undefined,
    flagged: search.flagged === true || search.flagged === 'true' ? true : undefined,
  }
}
