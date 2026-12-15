import { taskStateLabels } from '../../lib/contracts'
import type {
  LineageNode,
  LineageNodeStatus,
  LineageNodeType,
  RelatedGroup,
  RelatedItem,
  RelatedRootType,
} from '../../lib/types'

/**
 * The rules of the Knowledge explorer without its markup: which section a
 * relation belongs to, what a row says, how a list is counted and ordered, and
 * where a row leads (component-web-document-surfaces invariants 30 to 37).
 * Every value comes from the related read. Nothing here looks a record up.
 */

// ---- Reads -----------------------------------------------------------------

// The panel makes three kinds of request: the related read when it opens, the
// impact read when asked, and an evidence download for each click. Each keeps
// its own state, so a failure of one never hides what another showed.
export type ReadKind = 'related' | 'impact' | 'download'
export type ReadStatus = 'idle' | 'loading' | 'failed' | 'retrying' | 'loaded'
export interface ReadState<T> {
  status: ReadStatus
  // Every request and every reset takes a new number. An answer that names an
  // older one is late, and nextRead drops it.
  attempt: number
  data?: T
  error?: string
}
export type ReadEvent<T> =
  | { type: 'ask' }
  | { type: 'succeeded'; attempt: number; data: T }
  | { type: 'failed'; attempt: number; error: string }
  // The panel closed, or it shows another record or workspace.
  | { type: 'reset' }

export const idleRead: ReadState<never> = { status: 'idle', attempt: 0 }

export function isPending(state: ReadState<unknown>) {
  return state.status === 'loading' || state.status === 'retrying'
}

/**
 * The state table of one request.
 *
 * | State             | ask      | success | failure | late answer | reset |
 * | ----------------- | -------- | ------- | ------- | ----------- | ----- |
 * | idle, loaded      | loading  | -       | -       | unchanged   | idle  |
 * | loading, retrying | no-op    | loaded  | failed  | unchanged   | idle  |
 * | failed            | retrying | -       | -       | unchanged   | idle  |
 */
export function nextRead<T>(state: ReadState<T>, event: ReadEvent<T>): ReadState<T> {
  switch (event.type) {
    case 'ask':
      if (isPending(state)) return state
      return state.status === 'failed'
        ? { status: 'retrying', attempt: state.attempt + 1, error: state.error }
        : { status: 'loading', attempt: state.attempt + 1 }
    case 'succeeded':
      if (!isPending(state) || event.attempt !== state.attempt) return state
      return { status: 'loaded', attempt: state.attempt, data: event.data }
    case 'failed':
      if (!isPending(state) || event.attempt !== state.attempt) return state
      return { status: 'failed', attempt: state.attempt, error: event.error }
    case 'reset':
      return { status: 'idle', attempt: state.attempt + 1 }
  }
}

// What each request shows on its control or status line, and the message of a
// failure that carries none.
export const readText: Record<ReadKind, Record<ReadStatus, string> & { fallback: string }> = {
  related: {
    idle: 'Loading Knowledge explorer',
    loading: 'Loading Knowledge explorer',
    failed: 'Retry',
    retrying: 'Retrying…',
    loaded: '',
    fallback: 'Could not load Knowledge explorer.',
  },
  impact: {
    idle: 'Show work merged on an older version',
    loading: 'Reading merged work…',
    failed: 'Retry',
    retrying: 'Retrying…',
    loaded: '',
    fallback: 'Could not read merged work.',
  },
  download: {
    idle: 'Download',
    loading: 'Downloading…',
    failed: 'Download',
    retrying: 'Downloading…',
    loaded: 'Download',
    fallback: 'Could not download this evidence.',
  },
}

// ---- Sections --------------------------------------------------------------

interface RelationText {
  heading: string
  one: string
  many: string
}

const task = { one: 'task', many: 'tasks' }
const decision = { one: 'decision', many: 'decisions' }
const record = { one: 'record', many: 'records' }

const relationText: Record<string, RelationText> = {
  needed_by: { heading: 'Waiting on this', ...task },
  depends_on: { heading: 'Depends on', ...task },
  succeeded_by: { heading: 'Started over as', ...task },
  succeeds: { heading: 'Started over from', ...task },
  requirements: { heading: 'Serves', one: 'requirement', many: 'requirements' },
  designs: { heading: 'Governed by', one: 'System Design', many: 'System Designs' },
  pull_requests: { heading: 'Pull requests', one: 'pull request', many: 'pull requests' },
  merged_ranges: { heading: 'Merged ranges', one: 'merged range', many: 'merged ranges' },
  plan: { heading: 'Plan', one: 'plan', many: 'plans' },
  work_orders: { heading: 'Work orders', one: 'work order', many: 'work orders' },
  evidence: { heading: 'Evidence', one: 'file', many: 'files' },
  origins: { heading: 'Came from', ...record },
  tasks: { heading: 'Tasks that serve it', ...task },
  decisions: { heading: 'Decisions it cites', ...decision },
  blueprints: { heading: 'Blueprints', one: 'blueprint', many: 'blueprints' },
  sources: { heading: 'Based on', one: 'reference document', many: 'reference documents' },
  paths: { heading: 'Code it governs', one: 'path', many: 'paths' },
  superseded_by: { heading: 'Replaced by', ...decision },
  supersedes: { heading: 'Replaces', ...decision },
  documents: { heading: 'Cited by', one: 'document', many: 'documents' },
  indirect_decisions: { heading: '', ...decision },
  sibling_tasks: { heading: '', ...task },
  verdicts: { heading: '', one: 'verdict', many: 'verdicts' },
}

const delivery = ['pull_requests', 'merged_ranges', 'plan', 'work_orders']
const furtherOut = ['indirect_decisions', 'sibling_tasks', 'verdicts']

// Display order within each displayed record. The server's order differs, and a
// relation that this table does not name is skipped
// (component-web-document-surfaces invariant 31, State and failure).
const sectionOrder: Record<RelatedRootType, Array<string | string[]>> = {
  task: [
    'needed_by',
    'depends_on',
    'succeeded_by',
    'succeeds',
    'requirements',
    'designs',
    delivery,
    'evidence',
    'origins',
    furtherOut,
  ],
  requirement: ['tasks', 'decisions', 'blueprints', 'sources', 'origins'],
  system_design: ['tasks', 'decisions', 'paths', 'origins'],
  decision: ['superseded_by', 'supersedes', 'documents', 'origins', furtherOut],
}

export interface RelatedSection {
  kind: 'direct' | 'delivery' | 'further'
  key: string
  heading: string
  groups: RelatedGroup[]
}

const finishedStates = new Set(['merged', 'closed'])

export function relationHeading(relation: string, root: LineageNode) {
  if (relation === 'needed_by' && finishedStates.has(root.status?.state ?? '')) return 'Built on by'
  if (relation === 'tasks' && root.type === 'system_design') return 'Tasks it governs'
  return relationText[relation]?.heading ?? ''
}

export function relatedSections(root: LineageNode, groups: RelatedGroup[]): RelatedSection[] {
  const listed = groups.map((group) => withoutRoot(group, root)).filter((group) => group.items.length > 0)
  const named = (relation: string) => listed.filter((group) => group.relation === relation)
  return (sectionOrder[root.type as RelatedRootType] ?? [])
    .map((entry): RelatedSection => {
      if (typeof entry === 'string')
        return { kind: 'direct', key: entry, heading: relationHeading(entry, root), groups: named(entry) }
      const found = entry.flatMap(named)
      return entry === delivery
        ? { kind: 'delivery', key: 'delivery', heading: 'Delivery', groups: found }
        : { kind: 'further', key: 'further', heading: 'Further out', groups: found }
    })
    .filter((section) => section.groups.length > 0)
}

export const nodeKey = (node: LineageNode) => `${node.type}:${node.id}`

// The displayed record is never a row (invariant 31), and a row that is left
// out is not counted.
function withoutRoot(group: RelatedGroup, root: LineageNode): RelatedGroup {
  const items = group.items.filter((item) => nodeKey(item.node) !== nodeKey(root))
  return items.length === group.items.length
    ? group
    : { ...group, items, total: group.total - (group.items.length - items.length) }
}

// Tasks that are neither merged nor closed come first. Every other row, and a
// task whose state the read did not return, keeps the served order
// (invariant 33).
export function orderItems(items: RelatedItem[]) {
  const first = items.filter((item) => isUnfinished(item.node))
  return first.length === 0 ? items : [...first, ...items.filter((item) => !isUnfinished(item.node))]
}

function isUnfinished(node: LineageNode) {
  return node.type === 'task' && Boolean(node.status?.state) && !finishedStates.has(node.status?.state ?? '')
}

// ---- Counts ----------------------------------------------------------------

const firstRows = 6

// The rows a list shows, and the words of the control that shows the other
// returned rows. A list with no other rows has no control (invariant 36).
export function listRows(group: RelatedGroup, all: boolean) {
  const items = orderItems(group.items)
  const hidden = items.length - firstRows
  if (hidden <= 0) return { rows: items, control: '' }
  return all
    ? { rows: items, control: 'Show fewer' }
    : { rows: items.slice(0, firstRows), control: `Show ${hidden} more` }
}

// "6 tasks", or "at least 6 tasks" when the server stopped the count.
export function countText(group: RelatedGroup) {
  return `${totalText(group)} ${nounFor(group)}`
}

function totalText(group: RelatedGroup) {
  return group.total_capped ? `at least ${group.total}` : String(group.total)
}

function nounFor(group: RelatedGroup, total = group.total) {
  const text = relationText[group.relation] ?? record
  return total === 1 ? text.one : text.many
}

// The statement that a revealed list holds only part of its total, or nothing
// when the list is whole.
export function partialText(group: RelatedGroup) {
  if (group.total <= group.items.length) return ''
  return `This list shows ${group.items.length} of ${totalText(group)} ${nounFor(group)}.`
}

// ---- Words -----------------------------------------------------------------

export const stateNotReturned = 'state not returned'

const words = (value: string) => value.replaceAll('_', ' ')
const sentence = (value: string) => value.charAt(0).toUpperCase() + value.slice(1)

export function taskStateText(state?: string) {
  if (!state) return stateNotReturned
  return taskStateLabels[state] ?? sentence(words(state))
}

// The states of a decision, as the Decisions surface names them.
const decisionStateLabels: Record<string, string> = {
  confirmed: 'In force',
  superseded: 'Superseded',
  dismissed: 'Dismissed',
  proposed: 'Proposed',
}

const documentTypes = new Set<LineageNodeType>(['requirement', 'system_design', 'reference_document'])
// The classes that have no status, so a row says nothing about one.
const statelessTypes = new Set<LineageNodeType>(['repository_path', 'pull_request', 'commit_range', 'evidence'])

export interface RowState {
  text: string
  // Set only for an unfinished task, the one state that takes a tinted badge.
  badge?: 'attention' | 'accent' | 'positive' | 'default'
}

export function rowState(node: LineageNode): RowState | undefined {
  if (statelessTypes.has(node.type)) return undefined
  const status = node.status
  if (!status) return { text: stateNotReturned }
  if (documentTypes.has(node.type)) return status.archived ? { text: 'Archived' } : undefined
  if (node.type === 'verdict') return status.outcome ? undefined : { text: stateNotReturned }
  const state = status.state
  if (!state) return { text: stateNotReturned }
  if (node.type === 'decision') return { text: decisionStateLabels[state] ?? sentence(words(state)) }
  if (node.type !== 'task') return { text: sentence(words(state)) }
  if (!isUnfinished(node)) return { text: taskStateText(state) }
  const badge =
    state === 'awaiting_human'
      ? 'attention'
      : state === 'running' || state === 'claiming'
        ? 'accent'
        : state === 'approved'
          ? 'positive'
          : 'default'
  return { text: taskStateText(state), badge }
}

// "v20", "v20, current v21", or "current v21" when no link recorded a version.
export function versionText(item: RelatedItem) {
  const linked = item.version ? `v${item.version}` : ''
  const current = item.node.status?.current_version
  if (!current || current === item.version) return linked
  return linked ? `${linked}, current v${current}` : `current v${current}`
}

export interface RowTitle {
  // The DEC-n of a decision, before its statement.
  id?: string
  text: string
  // The part of a System Design title after its first colon, colon included.
  rest?: string
  // The whole title, for the tooltip of a title that takes more than two lines.
  full: string
}

const outcomeLabels: Record<string, string> = {
  approve: 'Approved',
  approved: 'Approved',
  changes_requested: 'Changes requested',
}

function outcomeText(outcome: string) {
  return outcomeLabels[outcome] ?? sentence(words(outcome))
}

export function rowTitle(node: LineageNode): RowTitle {
  const label = node.label?.trim() || node.id
  switch (node.type) {
    case 'decision': {
      // A decision with no statement is labelled "Decision DEC-n".
      const statement = label === node.id || label === `Decision ${node.id}` ? '' : label.replace(/^\(1\)\s+/, '')
      return { id: node.id, text: statement, full: statement ? `${node.id} ${statement}` : node.id }
    }
    case 'system_design': {
      const colon = label.indexOf(':')
      if (colon <= 0) return { text: label, full: label }
      return { text: label.slice(0, colon), rest: label.slice(colon), full: label }
    }
    case 'verdict': {
      // The returned label can carry a reviewer's name, so it is never shown.
      const text = node.status?.outcome ? outcomeText(node.status.outcome) : node.id
      return { text, full: text }
    }
    case 'pull_request':
      // The heading above the row already names the kind.
      return { text: label.replace(/^Pull request /, ''), full: label }
    case 'commit_range':
      // Two full commit IDs do not fit two lines. The tooltip keeps them.
      return {
        text: label.replace(/^Commit range /, '').replace(/\b([0-9a-f]{8})[0-9a-f]{32}(?:[0-9a-f]{24})?\b/gi, '$1'),
        full: label,
      }
    default:
      return { text: label, full: label }
  }
}

// How a line of text names a document: the part of a System Design title
// before its colon, and any other title whole.
export function shortName(node: LineageNode) {
  return rowTitle(node).text || node.id
}

// Several documents by name. A requirement and a System Design can share one,
// so each of those also names its kind.
function documentNames(nodes: LineageNode[]) {
  const distinct = [...new Map(nodes.map((node) => [nodeKey(node), node])).values()]
  return distinct
    .map((node) => {
      const name = shortName(node)
      const shared = distinct.some((other) => other !== node && shortName(other) === name)
      return shared ? `${name} (${documentKinds[node.type] ?? words(node.type)})` : name
    })
    .join(', ')
}

const documentKinds: Partial<Record<LineageNodeType, string>> = { system_design: 'System Design' }

export function placeText(status?: LineageNodeStatus) {
  const round = status?.review_round ? `Round ${status.review_round}` : ''
  const seat = status?.review_seat ? `seat ${status.review_seat}` : ''
  return sentence([round, seat].filter(Boolean).join(', '))
}

// The second line of a row: the documents that cite an indirect decision, or a
// verdict's round, seat, and task.
export function rowDetail(relation: string, item: RelatedItem) {
  if (relation === 'indirect_decisions') return item.through?.length ? `Cited by ${documentNames(item.through)}` : ''
  if (item.node.type !== 'verdict') return ''
  return [placeText(item.node.status), item.owner ? shortName(item.owner) : ''].filter(Boolean).join(' · ')
}

// The line of a collapsed "Further out" list: its total, and the record it was
// reached through.
export function furtherOutText(group: RelatedGroup, root: LineageNode): { text: string; names?: string } {
  const one = group.total === 1
  const total = sentence(totalText(group))
  if (group.relation === 'indirect_decisions') {
    return {
      text: `${total} ${one ? 'decision' : 'decisions'} behind those documents`,
      names: documentNames(group.items.flatMap((item) => item.through ?? [])) || undefined,
    }
  }
  if (group.relation === 'sibling_tasks') {
    const target = group.through ? shortName(group.through) : 'the same requirement'
    return { text: `${total} other ${one ? 'task also serves' : 'tasks also serve'} ${target}` }
  }
  return { text: `${total} ${one ? 'verdict cites or flags' : 'verdicts cite or flag'} ${root.id}` }
}

// ---- Work orders -----------------------------------------------------------

const orderStageLabels: Record<string, string> = {
  spec: 'Plan',
  risk: 'Risk check',
  implement: 'Implement',
  review: 'Review',
  verify: 'Verify',
}

const orderStateLabels: Record<string, string> = {
  queued: 'Queued',
  claimed: 'In progress',
  submitted: 'Submitted',
  completed: 'Completed',
  cancelled: 'Cancelled',
  stale: 'Out of date',
  timed_out: 'Timed out',
}

const openOrderStates = new Set(['queued', 'claimed', 'submitted'])

// An order without a stored row has no stage, so its ID stands in.
export function orderStageText(item: RelatedItem) {
  if (!item.stage) return item.node.label?.trim() || item.node.id
  return orderStageLabels[item.stage] ?? sentence(words(item.stage))
}

// A finished order shows its verdict, or else its own state. An open order
// always shows its own state, and a completed order is never called approved.
export function orderResultText(item: RelatedItem) {
  const state = item.node.status?.state
  if (item.verdict?.outcome && !(state && openOrderStates.has(state))) return outcomeText(item.verdict.outcome)
  if (!state) return 'Result not returned'
  return orderStateLabels[state] ?? sentence(words(state))
}

// "8 work orders, 3 reviews". The reviews are counted in the returned orders,
// so a list that holds only part of the total says so.
export function ordersText(group: RelatedGroup) {
  const reviews = group.items.filter((item) => item.stage === 'review').length
  const part = group.total_capped || group.total > group.items.length ? ` in the ${group.items.length} shown` : ''
  const reviewText = reviews > 0 ? `, ${reviews} ${reviews === 1 ? 'review' : 'reviews'}${part}` : ''
  return sentence(`${countText(group)}${reviewText}`)
}

// The link time of an order is when it was dispatched. A zero or malformed
// time is left out.
export function orderTime(item: RelatedItem) {
  return new Date(item.linked_at).getTime() > 0 ? item.linked_at : undefined
}

// ---- Destinations ----------------------------------------------------------

export type Destination =
  | { type: 'task'; taskId: string }
  | { type: 'blueprint'; taskId: string }
  | { type: 'planning'; session: string }
  | { type: 'requirement'; id: string; target?: number }
  | { type: 'design'; id: string; target?: number }
  | { type: 'reference'; hash: string }
  | { type: 'decision'; id: string }
  | { type: 'external'; href: string }
  | { type: 'evidence'; artifactId: string }
  | { type: 'unavailable'; reason: string }

const forgeSegment = '([A-Za-z0-9_.-]+)'
const pullRequestIdentity = new RegExp(`^${forgeSegment}/${forgeSegment}#([1-9]\\d{0,9})$`)
const commitRangeIdentity = new RegExp(`^${forgeSegment}/${forgeSegment}@([0-9a-fA-F]{7,64})\\.\\.([0-9a-fA-F]{7,64})$`)

function safeForgeRepository(owner: string, repository: string) {
  return ![owner, repository].some((segment) => segment === '.' || segment === '..')
}

const unavailable = (reason: string): Destination => ({ type: 'unavailable', reason })
const invalidID = unavailable('The record has no valid ID.')
const invalidAddress = unavailable('The GitHub address is invalid.')

// A blank or dot ID cannot name one path segment.
const validID = (id: string) => id.trim() !== '' && id !== '.' && id !== '..'

// The linked version of a document is selected only when it is not the current
// one (invariant 34).
function documentDestination(node: LineageNode, version?: number): Destination {
  const current = node.status?.current_version
  const target = version && current && version !== current ? version : undefined
  return { type: node.type === 'requirement' ? 'requirement' : 'design', id: node.id, target }
}

// A destination resolves only from the record's own identity or its returned
// owner, never from an ID prefix.
export function rowDestination({ node, owner, version }: RelatedItem): Destination {
  if (!validID(node.id)) return invalidID
  switch (node.type) {
    case 'task':
      return { type: 'task', taskId: node.id }
    case 'blueprint':
      return { type: 'blueprint', taskId: node.id }
    case 'planning_session':
      return { type: 'planning', session: node.id }
    case 'planning_bundle':
      return owner?.type === 'planning_session' && validID(owner.id)
        ? { type: 'planning', session: owner.id }
        : unavailable('The response did not name the planning session.')
    case 'work_order':
    case 'verdict':
      return owner?.type === 'task' && validID(owner.id)
        ? { type: 'task', taskId: owner.id }
        : unavailable('The response did not name the task.')
    case 'requirement':
    case 'system_design':
      return documentDestination(node, version)
    case 'reference_document':
      return version
        ? { type: 'reference', hash: `reference-${node.id}-v${version}` }
        : unavailable('The response did not include a reference version.')
    case 'decision':
      return /^DEC-\d+$/i.test(node.id) ? { type: 'decision', id: node.id } : invalidID
    case 'repository_path':
      return (owner?.type === 'system_design' || owner?.type === 'requirement') && validID(owner.id)
        ? documentDestination(owner)
        : unavailable('The response did not name the document.')
    case 'pull_request': {
      const match = pullRequestIdentity.exec(node.id)
      if (!match || !safeForgeRepository(match[1], match[2])) return invalidAddress
      return {
        type: 'external',
        href: `https://github.com/${encodeURIComponent(match[1])}/${encodeURIComponent(match[2])}/pull/${match[3]}`,
      }
    }
    case 'commit_range': {
      const match = commitRangeIdentity.exec(node.id)
      if (!match || !safeForgeRepository(match[1], match[2])) return invalidAddress
      return {
        type: 'external',
        href: `https://github.com/${encodeURIComponent(match[1])}/${encodeURIComponent(match[2])}/compare/${match[3]}...${match[4]}`,
      }
    }
    case 'evidence':
      return { type: 'evidence', artifactId: node.id }
    default:
      // Versions fold into their records, so no version node is listed.
      return invalidID
  }
}
