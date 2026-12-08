// The crate line's presentation of served values: the colour and name of each
// phase, the six stations in line order, and the place of each served task.
// Every phase and station comes from the crate insight view; this file
// derives none of them from tasks or events (component-crates invariants 21
// and 34; DEC-143(3); DEC-161(1)).
import type { CrateInsightTask, CratePhase, CrateStation } from '../../lib/types'

// One block on the line: a member task where the insight view places it,
// with the title and the verbatim next-action label from the crate read.
export interface LineBlock {
  id: string
  phase: CratePhase
  station: CrateStation
  baseBranch: string
  // From the crate read, joined by task ID. Absent while the two reads
  // disagree about the task, and then the card shows only what it has.
  title?: string
  label?: string
}

// The colour of each phase and the name the legend gives it
// (req-crate-insights AC-1.2).
export const phaseMeta: Record<CratePhase, { label: string; color: string }> = {
  queued: { label: 'Queued', color: 'var(--color-faint)' },
  planning: { label: 'Planning', color: 'var(--color-info)' },
  building: { label: 'Building', color: 'var(--color-primary)' },
  review: { label: 'In review', color: 'var(--color-document)' },
  needs_you: { label: 'Waits on a person', color: 'var(--color-attention-dot)' },
  blocked: { label: 'Blocked by a task', color: 'var(--color-failure)' },
  merged: { label: 'Merged', color: 'var(--color-positive)' },
  closed: { label: 'Closed', color: 'var(--color-edge)' },
}

// The legend's order.
export const phaseOrder: CratePhase[] = [
  'queued',
  'planning',
  'building',
  'review',
  'needs_you',
  'blocked',
  'merged',
  'closed',
]

// The six stations of the line, in line order (req-crate-insights AC-1.1).
// Closed tasks sit aside, off the line, at no station.
export type LineStation = Exclude<CrateStation, 'aside'>

export const lineStations: Array<{ id: LineStation; label: string }> = [
  { id: 'intake', label: 'Queued' },
  { id: 'plan', label: 'Plan' },
  { id: 'build', label: 'Build' },
  { id: 'review', label: 'Review' },
  { id: 'gate', label: 'Merge gate' },
  { id: 'crate', label: 'Merged' },
]

// Where each served task is, in the served task order: its served phase,
// station, and base branch (component-crates invariant 34).
export function placesOf(
  tasks: CrateInsightTask[],
): Array<{ id: string; phase: CratePhase; station: CrateStation; baseBranch: string }> {
  return tasks.map((task) => ({
    id: task.id,
    phase: task.phase,
    station: task.station,
    baseBranch: task.base_branch,
  }))
}

// The number of blocks at each station of the line.
export function stationCounts(blocks: Array<{ station: CrateStation }>) {
  const counts = Object.fromEntries(lineStations.map((station) => [station.id, 0])) as Record<LineStation, number>
  for (const block of blocks) if (block.station !== 'aside') counts[block.station] += 1
  return counts
}

// The phases the line shows, in legend order.
export function phasesInUse(blocks: Array<{ phase: CratePhase }>) {
  return phaseOrder.filter((phase) => blocks.some((block) => block.phase === phase))
}
