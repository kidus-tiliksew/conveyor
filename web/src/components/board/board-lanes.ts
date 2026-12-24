import type { Query, QueryClient } from '@tanstack/react-query'
import { fetchBoardLanePage, fetchBoardLanes } from '../../lib/api'
import { type GroupKey, stageGroups } from '../../lib/contracts'
import type { ActivitySummary, BoardLanePage, BoardLanesResponse } from '../../lib/types'

/** The cards that a column shows first, and the cards that each Show more adds. */
export const boardLanePageSize = 30

// The server's largest page.
const boardLaneMaxLimit = 200

export interface BoardLane {
  items: ActivitySummary[]
  // The server's count of every matching task in the column.
  total: number
  // How many cards the person opened. A refresh reads this many again.
  depth: number
  // What the last Show more added, for the focus move and the announcement.
  added?: { ids: string[]; loaded: number; total: number }
}

/**
 * Everything the Board shows for one workspace and filter. It is one cache
 * entry, so a card can never be in two columns that were read apart.
 */
export interface BoardLanesSnapshot {
  lanes: Record<GroupKey, BoardLane>
  // The last all-columns answer as the server sent it. Its tag stands for that
  // answer only, never for the joined columns above.
  held?: { limit: number; answer: BoardLanesResponse }
  // The columns do not fit together, because a write crossed the reads. The
  // next refresh reads without a tag and does not ask for another repair.
  repair: boolean
  // Counts the refreshes, so a column error ends with the next good one.
  pass: number
}

export interface BoardLaneSelection {
  workspace: string
  filter: Record<string, string[]>
}

// The key starts like every activity key, so each act that refreshes the
// workspace's activity refreshes the Board too.
export function boardLanesQueryKey({ workspace, filter }: BoardLaneSelection) {
  return ['activity', workspace, 'board-lanes', { filter, limit: boardLanePageSize }] as const
}

/** Drops the tag, so the next refresh reads every column in full. */
export function boardLanesWithoutTag(snapshot: BoardLanesSnapshot | undefined): BoardLanesSnapshot | undefined {
  return snapshot && { ...snapshot, held: undefined }
}

export function boardLanesExpanded(snapshot: BoardLanesSnapshot | undefined) {
  return snapshot !== undefined && stageGroups.some(({ key }) => snapshot.lanes[key].depth > boardLanePageSize)
}

/** Whether the entry is still cached and a read of it has not settled. */
export function boardLaneReadRunning(queryClient: QueryClient, query: Query) {
  // A removed entry can stay in its fetching state for good.
  return query.state.fetchStatus !== 'idle' && queryClient.getQueryCache().get(query.queryHash) === query
}

type LaneRows = Pick<BoardLanePage, 'items' | 'total'>

// Puts newly read rows into one column. A task is in one column only, and the
// newest read decides which. A row that the column already holds keeps its
// place. crossed reports that the reads did not fit together.
function boardLaneJoin(lanes: Record<GroupKey, BoardLane>, lane: GroupKey, page: LaneRows) {
  const incoming = new Map(page.items.map((item) => [item.task.id, item]))
  let crossed = incoming.size < page.items.length
  const joined = { ...lanes }
  for (const { key } of stageGroups) {
    if (key === lane || !lanes[key].items.some((item) => incoming.has(item.task.id))) continue
    crossed = true
    joined[key] = { ...lanes[key], items: lanes[key].items.filter((item) => !incoming.has(item.task.id)) }
  }
  const items = lanes[lane].items.map((item) => {
    const newer = incoming.get(item.task.id)
    if (newer) crossed = true
    incoming.delete(item.task.id)
    return newer ?? item
  })
  joined[lane] = { ...lanes[lane], items: [...items, ...incoming.values()], total: page.total }
  return { lanes: joined, crossed }
}

// A column holds every row up to its depth, or all its rows.
const boardLaneShort = (lane: BoardLane) => lane.items.length < Math.min(lane.depth, lane.total)

// Keeps the opened depth, but not past the last page that has a task.
const boardLaneDepth = (depth: number, total: number) =>
  Math.min(depth, Math.max(1, Math.ceil(total / boardLanePageSize)) * boardLanePageSize)

type Publish = (update: (snapshot: BoardLanesSnapshot) => BoardLanesSnapshot) => void

// One pass over the columns at the depth that the person opened. One request
// covers all columns up to the server's largest page. Only a deeper column
// needs its own requests after it.
async function boardLanePass(
  selection: BoardLaneSelection,
  signal: AbortSignal,
  current: BoardLanesSnapshot | undefined,
  publish: Publish,
): Promise<BoardLanesSnapshot> {
  const depthOf = (key: GroupKey) => current?.lanes[key].depth ?? boardLanePageSize
  const limit = Math.min(boardLaneMaxLimit, Math.max(...stageGroups.map(({ key }) => depthOf(key))))
  const held = !current?.repair && current?.held?.limit === limit ? current.held.answer : undefined
  const answer = await fetchBoardLanes({ ...selection, signal, limit, held })
  // The queue has moved on after a cancel, so a late reply must change nothing.
  signal.throwIfAborted()

  let crossed = false
  let lanes = Object.fromEntries(
    stageGroups.map(({ key }) => [key, { items: [], total: 0, depth: depthOf(key) }]),
  ) as unknown as Record<GroupKey, BoardLane>
  const join = (key: GroupKey, page: LaneRows) => {
    const next = boardLaneJoin(lanes, key, page)
    lanes = next.lanes
    crossed ||= next.crossed
  }
  for (const { key } of stageGroups) {
    const page = answer.lanes[key]
    join(key, { items: page.items.slice(0, depthOf(key)), total: page.total })
  }

  const deep = stageGroups.filter(({ key }) => Math.min(depthOf(key), lanes[key].total) > boardLaneMaxLimit)
  // The new answer replaced the old one, so the old tag must not survive a
  // failure of the requests below.
  if (deep.length > 0 && answer !== held) publish((snapshot) => ({ ...snapshot, held: undefined }))
  for (const { key } of deep) {
    const { total } = lanes[key]
    const end = Math.min(depthOf(key), total)
    for (let offset = boardLaneMaxLimit; offset < end; offset += boardLaneMaxLimit) {
      const page = await fetchBoardLanePage({
        ...selection,
        signal,
        lane: key,
        limit: Math.min(boardLaneMaxLimit, end - offset),
        offset,
      })
      signal.throwIfAborted()
      if (page.total !== total) crossed = true
      join(key, page)
    }
  }
  for (const { key } of stageGroups) {
    if (boardLaneShort(lanes[key])) crossed = true
    lanes[key] = { ...lanes[key], depth: boardLaneDepth(lanes[key].depth, lanes[key].total) }
  }
  return { lanes, held: { limit, answer }, repair: crossed, pass: (current?.pass ?? 0) + 1 }
}

/**
 * Reads the whole Board again. It must run inside the workspace's request
 * queue, because it starts from the columns as the last queued read left them.
 */
export async function refreshBoardLanes(
  queryClient: QueryClient,
  selection: BoardLaneSelection,
  signal: AbortSignal,
): Promise<BoardLanesSnapshot> {
  const queryKey = boardLanesQueryKey(selection)
  const publish: Publish = (update) => {
    queryClient.setQueryData<BoardLanesSnapshot>(queryKey, (snapshot) => snapshot && update(snapshot))
  }
  const current = queryClient.getQueryData<BoardLanesSnapshot>(queryKey)
  const snapshot = await boardLanePass(selection, signal, current, publish)
  if (!snapshot.repair || current?.repair) return { ...snapshot, repair: false }
  // Show each task once now, then read once more. A board that still changes
  // waits for its next change, so this never loops.
  queryClient.setQueryData<BoardLanesSnapshot>(queryKey, snapshot)
  return { ...(await boardLanePass(selection, signal, snapshot, publish)), repair: false }
}

/**
 * Adds the next page of one column. enqueue is the workspace's request queue.
 * The signal ends when the person leaves this workspace or filter.
 */
export async function appendBoardLane(
  queryClient: QueryClient,
  selection: BoardLaneSelection,
  lane: GroupKey,
  signal: AbortSignal,
  enqueue: (request: () => Promise<void>) => Promise<void>,
): Promise<void> {
  const queryKey = boardLanesQueryKey(selection)
  const query = queryClient.getQueryCache().find({ queryKey, exact: true })
  if (!query) return
  // A refresh stores its result just after its queue turn ends. Without this
  // wait, this turn could start from the older columns and put them back. The
  // check and the enqueue below have no wait between them.
  while (boardLaneReadRunning(queryClient, query)) await query.promise?.catch(() => undefined)
  signal.throwIfAborted()
  return enqueue(async () => {
    const loaded = queryClient.getQueryData<BoardLanesSnapshot>(queryKey)?.lanes[lane]
    if (!loaded || loaded.items.length >= loaded.total) return
    const offset = loaded.items.length
    const page = await fetchBoardLanePage({ ...selection, signal, lane, limit: boardLanePageSize, offset })
    signal.throwIfAborted()
    let repair = false
    // Storing the page clears a failed refresh's error, so the failed refresh
    // runs again here and the columns do not stay old without a warning.
    const refreshFailed = query.state.status === 'error'
    queryClient.setQueryData<BoardLanesSnapshot>(queryKey, (snapshot) => {
      if (!snapshot) return snapshot
      const { lanes, crossed } = boardLaneJoin(snapshot.lanes, lane, page)
      const held = new Set(snapshot.lanes[lane].items.map((item) => item.task.id))
      const ids = lanes[lane].items.flatMap((item) => (held.has(item.task.id) ? [] : [item.task.id]))
      lanes[lane] = {
        ...lanes[lane],
        depth: boardLaneDepth(loaded.depth + boardLanePageSize, page.total),
        added: { ids, loaded: lanes[lane].items.length, total: page.total },
      }
      repair = crossed || refreshFailed || page.total !== loaded.total || boardLaneShort(lanes[lane])
      return { ...snapshot, lanes, repair }
    })
    // A refresh that already waits in the queue becomes the repair.
    if (repair) void query.fetch().catch(() => undefined)
  })
}
