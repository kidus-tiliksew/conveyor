// The Board map's model (req-board-map; component-web-task-surfaces, Board
// map), built in the browser from the one task-map read. Every status comes
// from the stated next action, and every label from the read (DEC-276).
import { Ban, Check, CircleDot, Diamond, GitMerge, type LucideIcon, Pause, Play, UserRound, X } from 'lucide-react'
import type { TaskMapItem, TaskMapLegendGroupId, TaskMapResponse, TaskMapStatus } from '../../../lib/types'

export type GraphStatus = TaskMapStatus | 'merged' | 'closed'

export interface GraphTask {
  id: string
  title: string
  repo: string
  status: GraphStatus
  state: string
  actionActor?: string
  actionLabel?: string
  actionSummary?: string
  lastEventAt: string
  dependsOn: string[]
  // The unmerged dependencies. A task with at least one carries the dependency
  // mark beside its stated status (req-board-map AC-2.2). A closed one cannot
  // be satisfied.
  blocking: Array<{ id: string; title: string; unsatisfiable: boolean }>
  requirements: Array<{ id: string; title: string }>
  // Present only for tasks the read named as a dependency but did not return
  // as an item of its own.
  stub?: boolean
  // A stub's served label. It has no next action to state one.
  stubLabel?: string
}

export interface TaskGraphModel {
  tasks: Map<string, GraphTask>
  dependents: Map<string, string[]>
  // The number of open tasks that depend on each task directly or
  // transitively, which its node shows only when it is at least one
  // (req-board-map AC-2.2).
  unblocks: Map<string, number>
  // The served label of each status a requirement's summary counts.
  statusLabels: Map<GraphStatus, string>
  // The served legend groups, in the server's order.
  legendGroups: TaskMapResponse['legend_groups']
}

// The treatment follows only the stated actor, judgment flag, and kind
// (req-board-map AC-2.1; req-operator-next-action AC-1.7). Merged and closed
// tasks keep their terminal presentation. Waiting on another task is a
// separate dependency mark, never a status, so GraphStatus holds exactly what
// this returns. A requirement insight row, which
// lists only open tasks, passes its next action alone.
export function statusOf(item: Pick<TaskMapItem, 'next_action'> & { state?: TaskMapItem['state'] }): GraphStatus {
  const action = item.next_action
  if (item.state === 'merged') return 'merged'
  if (item.state === 'closed') return 'closed'
  if (action.actor === 'dependency') return 'blocked'
  if (action.judgment) {
    if (action.kind === 'plan_approval') return 'plan_gate'
    if (action.kind === 'merge_approval') return 'merge_gate'
    return 'needs_you'
  }
  if (action.actor === 'agent') return action.kind === 'working' ? 'running' : 'ready'
  // The factory handling it, or a mechanical operator step.
  return 'parked'
}

export const DONE: ReadonlySet<GraphStatus> = new Set(['merged', 'closed'])

const legendGroupIds: TaskMapLegendGroupId[] = ['needs_you', 'working', 'queued', 'blocked', 'finished']

const isText = (value: unknown) => typeof value === 'string' && value.trim() !== ''

// The read, once it holds everything the map prints: each task's label, one
// labelled entry for each dependency it does not carry, and the summary and
// legend labels. An answer that lacks any of it, as an older server's does, is
// an error before it can replace the last complete map
// (component-web-task-surfaces rule 3).
export function completeTaskMap(map: TaskMapResponse): TaskMapResponse {
  const arrays = [map?.tasks, map?.requirements, map?.hidden_dependencies, map?.status_labels, map?.legend_groups]
  if (!arrays.every(Array.isArray)) throw incompleteMap()
  const carried = new Set([...map.tasks, ...map.hidden_dependencies].map((entry) => entry.id))
  const statuses = new Set(map.status_labels.filter((entry) => isText(entry.label)).map((entry) => entry.id))
  const groups = new Set(
    map.legend_groups
      .filter((entry) => isText(entry.label) && Object.hasOwn(statusMeta, entry.status))
      .map((entry) => entry.id),
  )
  const complete =
    map.tasks.every(
      (item) => isText(item.next_action?.label) && (item.depends_on ?? []).every((id) => carried.has(id)),
    ) &&
    map.hidden_dependencies.every(
      (entry) => isText(entry.id) && typeof entry.title === 'string' && isText(entry.state) && isText(entry.label),
    ) &&
    summaryOrder.every((id) => statuses.has(id)) &&
    legendGroupIds.every((id) => groups.has(id))
  if (!complete) throw incompleteMap()
  return map
}

const incompleteMap = () => new Error('The server sent an incomplete map.')

export const EMPTY_TASK_MAP: TaskMapResponse = {
  tasks: [],
  requirements: [],
  hidden_dependencies: [],
  status_labels: [],
  legend_groups: [],
}

// Takes a map completeTaskMap accepted, or the empty one before the first
// read.
export function buildModel(map: Omit<TaskMapResponse, 'requirements'>): TaskGraphModel {
  const items = map.tasks
  const tasks = new Map<string, GraphTask>()
  for (const item of items) {
    tasks.set(item.id, {
      id: item.id,
      title: item.title || item.id,
      repo: item.repo,
      status: statusOf(item),
      state: item.state,
      actionActor: item.next_action?.actor,
      actionLabel: item.next_action?.label,
      actionSummary: item.next_action?.summary,
      lastEventAt: item.last_event_at,
      dependsOn: item.depends_on ?? [],
      blocking: [],
      requirements: (item.requirements ?? []).map(({ id, title }) => ({ id, title })),
    })
  }
  // A dependency the read did not carry as a task still deserves a node, with
  // the title, state, and label the read serves for it.
  const hidden = new Map(map.hidden_dependencies.map((entry) => [entry.id, entry]))
  for (const item of items) {
    for (const id of item.depends_on ?? []) {
      if (tasks.has(id)) continue
      const entry = hidden.get(id)
      if (!entry) throw incompleteMap()
      tasks.set(id, {
        id,
        title: entry.title || id,
        repo: '',
        status: entry.state === 'merged' ? 'merged' : entry.state === 'closed' ? 'closed' : 'parked',
        state: entry.state,
        lastEventAt: '',
        dependsOn: [],
        blocking: [],
        requirements: [],
        stub: true,
        stubLabel: entry.label,
      })
    }
  }
  for (const item of items) {
    const task = tasks.get(item.id)
    if (!task) continue
    task.blocking = (item.blocking_task_ids ?? []).map((id) => ({
      id,
      title: tasks.get(id)?.title ?? id,
      unsatisfiable: item.unsatisfiable_task_ids?.includes(id) ?? false,
    }))
  }
  const dependents = new Map<string, string[]>()
  for (const task of tasks.values()) {
    for (const id of task.dependsOn) {
      const list = dependents.get(id)
      if (list) list.push(task.id)
      else dependents.set(id, [task.id])
    }
  }
  return {
    tasks,
    dependents,
    unblocks: openDownstreamCounts(tasks, dependents).counts,
    statusLabels: new Map(map.status_labels.map((entry) => [entry.id, entry.label])),
    legendGroups: map.legend_groups,
  }
}

// Each task's count of distinct open tasks downstream, in one pass per build
// rather than a walk from every task (component-web-task-surfaces, Board map
// Model). Tarjan's algorithm follows dependents; as each strongly connected
// component closes, every component it reaches has closed already, so its
// reachable open tasks are its own open members joined with theirs, kept as a
// bitset over the open tasks. Each edge between components is relaxed once,
// and `relaxed` counts those unions. A task counts the rest of its component,
// and itself only on a cycle, as the walk it replaces does.
export function openDownstreamCounts(
  tasks: Map<string, GraphTask>,
  dependents: Map<string, string[]>,
): { counts: Map<string, number>; relaxed: number } {
  const ids = [...tasks.keys()]
  const slot = new Map(ids.map((id, index) => [id, index]))
  const next = ids.map((id) =>
    (dependents.get(id) ?? []).flatMap((dependent) => {
      const index = slot.get(dependent)
      return index === undefined ? [] : [index]
    }),
  )
  // Open tasks get consecutive bits.
  const bit = new Int32Array(ids.length).fill(-1)
  let open = 0
  ids.forEach((id, index) => {
    const status = tasks.get(id)?.status
    if (status && !DONE.has(status)) bit[index] = open++
  })
  const words = (open + 31) >>> 5
  const order = new Int32Array(ids.length).fill(-1)
  const low = new Int32Array(ids.length)
  const component = new Int32Array(ids.length).fill(-1)
  const onStack = new Uint8Array(ids.length)
  const stack: number[] = []
  const reach: Uint32Array[] = []
  const counts = new Map<string, number>()
  let visited = 0
  let relaxed = 0
  for (let root = 0; root < ids.length; root++) {
    if (order[root] !== -1) continue
    order[root] = low[root] = visited++
    stack.push(root)
    onStack[root] = 1
    // Each frame is a task and the next of its dependents to follow.
    const frames: Array<[number, number]> = [[root, 0]]
    while (frames.length > 0) {
      const frame = frames[frames.length - 1]
      const [node, edge] = frame
      if (edge < next[node].length) {
        frame[1]++
        const dependent = next[node][edge]
        if (order[dependent] === -1) {
          order[dependent] = low[dependent] = visited++
          stack.push(dependent)
          onStack[dependent] = 1
          frames.push([dependent, 0])
        } else if (onStack[dependent]) low[node] = Math.min(low[node], order[dependent])
        continue
      }
      frames.pop()
      if (frames.length > 0) {
        const parent = frames[frames.length - 1][0]
        low[parent] = Math.min(low[parent], low[node])
      }
      if (low[node] !== order[node]) continue
      const id = reach.length
      const members: number[] = []
      let member: number
      do {
        member = stack.pop() as number
        onStack[member] = 0
        component[member] = id
        members.push(member)
      } while (member !== node)
      const set = new Uint32Array(words)
      let cyclic = members.length > 1
      for (const index of members) {
        if (bit[index] >= 0) set[bit[index] >>> 5] |= 1 << (bit[index] & 31)
        for (const dependent of next[index]) {
          if (component[dependent] === id) {
            if (dependent === index) cyclic = true
            continue
          }
          const other = reach[component[dependent]]
          for (let word = 0; word < words; word++) set[word] |= other[word]
          relaxed++
        }
      }
      reach.push(set)
      let size = 0
      for (const word of set) size += popcount(word)
      for (const index of members) counts.set(ids[index], size - (!cyclic && bit[index] >= 0 ? 1 : 0))
    }
  }
  return { counts, relaxed }
}

function popcount(word: number) {
  let value = word - ((word >>> 1) & 0x55555555)
  value = (value & 0x33333333) + ((value >>> 2) & 0x33333333)
  return (((value + (value >>> 4)) & 0x0f0f0f0f) * 0x01010101) >>> 24
}

export function walk(
  start: string,
  direction: 'up' | 'down',
  tasks: Map<string, GraphTask>,
  dependents: Map<string, string[]>,
): Set<string> {
  const seen = new Set<string>()
  const stack = [start]
  while (stack.length > 0) {
    const id = stack.pop() as string
    const next = direction === 'up' ? (tasks.get(id)?.dependsOn ?? []) : (dependents.get(id) ?? [])
    for (const neighbour of next) {
      if (seen.has(neighbour)) continue
      seen.add(neighbour)
      stack.push(neighbour)
    }
  }
  return seen
}

// Each status's icon. It lives beside the status table, not in the map's
// node code, so the crate page and the insight rows can show it without
// loading React Flow or the ELK layout (DEC-76).
export const statusIcon: Record<GraphStatus, LucideIcon> = {
  blocked: Ban,
  plan_gate: Diamond,
  merge_gate: GitMerge,
  needs_you: UserRound,
  running: Play,
  ready: CircleDot,
  parked: Pause,
  merged: Check,
  closed: X,
}

export const statusMeta: Record<GraphStatus, { tone: string; ring: string; dot: string }> = {
  blocked: { tone: 'text-failure', ring: 'border-failure', dot: 'bg-failure' },
  plan_gate: { tone: 'text-attention', ring: 'border-attention-dot', dot: 'bg-attention-dot' },
  merge_gate: { tone: 'text-attention', ring: 'border-attention-dot', dot: 'bg-attention-dot' },
  needs_you: { tone: 'text-attention', ring: 'border-attention-dot', dot: 'bg-attention-dot' },
  running: { tone: 'text-primary', ring: 'border-primary', dot: 'bg-primary' },
  ready: { tone: 'text-positive', ring: 'border-positive', dot: 'bg-positive' },
  parked: { tone: 'text-muted', ring: 'border-muted', dot: 'bg-muted' },
  merged: { tone: 'text-positive', ring: 'border-positive', dot: 'bg-positive' },
  closed: { tone: 'text-faint', ring: 'border-edge', dot: 'bg-faint' },
}

// What a task shows as its status text: the stated next action's label,
// verbatim, or the served label of a dependency the read did not carry.
export const labelOf = (task: GraphTask) => task.stubLabel ?? task.actionLabel ?? ''

// The map's status legend gathers the stated labels into the five states a
// person scans for. A factory step reads as work in hand, and a mechanical
// operator step, such as a job failure, as the operator's; the labels stay
// verbatim in the legend's detail. The server names the groups.
export function statusGroupOf(task: GraphTask): TaskMapLegendGroupId {
  switch (task.status) {
    case 'blocked':
      return 'blocked'
    case 'plan_gate':
    case 'merge_gate':
    case 'needs_you':
      return 'needs_you'
    case 'running':
      return 'working'
    case 'merged':
    case 'closed':
      return 'finished'
    case 'parked':
      if (task.actionActor === 'operator') return 'needs_you'
      if (task.actionActor === 'factory') return 'working'
      return 'queued'
    default:
      return 'queued'
  }
}

// Every open treatment statusOf yields, the neutral one included.
export const summaryOrder: TaskMapStatus[] = [
  'blocked',
  'plan_gate',
  'merge_gate',
  'needs_you',
  'running',
  'ready',
  'parked',
]

export const statusOrder: GraphStatus[] = [...summaryOrder, 'merged', 'closed']
