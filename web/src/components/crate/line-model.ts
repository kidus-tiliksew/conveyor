// The crate line's presentation of served values: the colour of each phase,
// the place of each served task, and the check that an answer holds the whole
// line. Every phase, station, count, label, and order comes from the crate
// insight view; this file derives none of them from tasks or events
// (component-crates rule 9; DEC-227(3); DEC-232(5)).
import type { CrateInsight, CrateLine, CrateLineStation, CratePhase, CrateStation, CrateTask } from '../../lib/types'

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

// The colour of each phase.
export const phaseColors: Record<CratePhase, string> = {
  queued: 'var(--color-faint)',
  planning: 'var(--color-info)',
  building: 'var(--color-primary)',
  review: 'var(--color-document)',
  needs_you: 'var(--color-attention-dot)',
  blocked: 'var(--color-failure)',
  merged: 'var(--color-positive)',
  closed: 'var(--color-edge)',
}

// The name and colour of each phase on the branch map. The line takes its
// names from the insight view and only its colours from this file.
export const phaseMeta: Record<CratePhase, { label: string; color: string }> = {
  queued: { label: 'Queued', color: phaseColors.queued },
  planning: { label: 'Planning', color: phaseColors.planning },
  building: { label: 'Building', color: phaseColors.building },
  review: { label: 'In review', color: phaseColors.review },
  needs_you: { label: 'Waits on a person', color: phaseColors.needs_you },
  blocked: { label: 'Blocked by a task', color: phaseColors.blocked },
  merged: { label: 'Merged', color: phaseColors.merged },
  closed: { label: 'Closed', color: phaseColors.closed },
}

// A station of the line. Closed tasks sit aside, off the line, at no station.
export type LineStation = CrateLineStation['id']

const lineStationIds: LineStation[] = ['intake', 'plan', 'build', 'review', 'gate', 'crate']

// The served line, or undefined when a value the line needs is missing, as in
// an answer from a server that does not serve them yet. The page then says
// that the line did not load. It never counts, names, or orders by itself.
export function completeLine(insight: CrateInsight | undefined): CrateLine | undefined {
  const line = insight?.line as Partial<CrateLine> | undefined
  if (!Array.isArray(line?.stations) || !Array.isArray(line.legend)) return undefined
  const { stations, legend } = line
  const named = (value: unknown) => typeof value === 'string' && value !== ''
  const whole =
    stations.length === lineStationIds.length &&
    lineStationIds.every((id) => stations.some((station) => station.id === id)) &&
    stations.every(
      (station) =>
        named(station.label) &&
        named(station.short_label) &&
        typeof station.count === 'number' &&
        Array.isArray(station.files) &&
        station.files.every(Array.isArray) &&
        station.tone in phaseColors,
    ) &&
    Object.keys(phaseColors).every((phase) => legend.some((entry) => entry.phase === phase)) &&
    legend.every((entry) => entry.phase in phaseColors && named(entry.label) && typeof entry.visible === 'boolean')
  return whole ? { stations, legend } : undefined
}

// What the scene places: the blocks in the served task order, and the served
// files of each station. The key changes when either of them changes.
export interface ShownLine {
  key: string
  blocks: LineBlock[]
  files: Partial<Record<LineStation, string[][]>>
}

export const nothingShown: ShownLine = { key: '', blocks: [], files: {} }

// The blocks and files of an answer, or the shown ones when the answer moves
// no block, so a refetch that serves the same values keeps the scene's
// placement. A change of a station's files alone reaches the scene
// (DEC-232(5)).
export function nextShown(
  shown: ShownLine,
  insight: CrateInsight | undefined,
  rows: Map<string, CrateTask>,
): ShownLine {
  if (!insight) return shown.key === '' ? shown : nothingShown
  const blocks = insight.tasks.map((task): LineBlock => {
    const row = rows.get(task.id)
    return {
      id: task.id,
      phase: task.phase,
      station: task.station,
      baseBranch: task.base_branch,
      title: row?.title,
      label: row?.next_action.label,
    }
  })
  const key = JSON.stringify([
    blocks.map((block) => [block.id, block.station, block.phase, block.baseBranch, block.title, block.label]),
    insight.line.stations.map((station) => [station.id, station.files]),
  ])
  if (key === shown.key) return shown
  return {
    key,
    blocks,
    files: Object.fromEntries(insight.line.stations.map((station) => [station.id, station.files])),
  }
}
