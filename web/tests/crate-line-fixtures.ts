// The `line` of a mocked crate insight view, as internal/crateinsight serves
// it for the same tasks: every count matches the tasks, and the files are the
// ones the spec states.
import type { CrateInsight, CrateLine, CrateLineStation, CratePhase } from '../src/lib/types'

type StationId = CrateLineStation['id']

interface LineWords {
  stations: Array<[id: StationId, label: string, short: string, tone: CratePhase]>
  legend: Array<[phase: CratePhase, label: string]>
}

const servedWords: LineWords = {
  stations: [
    ['intake', 'Queued', 'Queued', 'queued'],
    ['plan', 'Plan', 'Plan', 'planning'],
    ['build', 'Build', 'Build', 'building'],
    ['review', 'Review', 'Review', 'review'],
    ['gate', 'Merge gate', 'Gate', 'needs_you'],
    ['crate', 'Merged', 'Merged', 'merged'],
  ],
  legend: [
    ['queued', 'Queued'],
    ['planning', 'Planning'],
    ['building', 'Building'],
    ['review', 'In review'],
    ['needs_you', 'Waits on a person'],
    ['blocked', 'Blocked by a task'],
    ['merged', 'Merged'],
    ['closed', 'Closed'],
  ],
}

// Words that the page holds nowhere, so a spec that finds them on the line
// proves that the line shows the served ones.
export const distinctWords: LineWords = {
  stations: [
    ['intake', 'Dock', 'Dk', 'queued'],
    ['plan', 'Sketch', 'Sk', 'planning'],
    ['build', 'Forge', 'Fg', 'building'],
    ['review', 'Inspect', 'In', 'review'],
    ['gate', 'Finish', 'End', 'needs_you'],
    ['crate', 'Landed', 'Ld', 'merged'],
  ],
  legend: [
    ['queued', 'Idle'],
    ['planning', 'Drafting'],
    ['building', 'Craft'],
    ['review', 'Checking'],
    ['needs_you', 'Asks someone'],
    ['blocked', 'Held back'],
    ['merged', 'Home'],
    ['closed', 'Dropped'],
  ],
}

export function servedLine(
  tasks: Array<Pick<CrateInsight['tasks'][number], 'phase' | 'station'>>,
  files: Partial<Record<StationId, string[][]>> = {},
  words: LineWords = servedWords,
): CrateLine {
  const belt: StationId[] = ['plan', 'build', 'review', 'gate']
  return {
    stations: words.stations.map(([id, label, short_label, tone]) => {
      const here = tasks.filter((task) => task.station === id)
      const attention = belt.includes(id) && here.some((task) => task.phase === 'needs_you')
      return {
        id,
        label,
        short_label,
        count: here.length,
        files: files[id] ?? [],
        tone: attention ? 'needs_you' : tone,
      }
    }),
    legend: words.legend.map(([phase, label]) => ({
      phase,
      label,
      visible: tasks.some((task) => task.phase === phase),
    })),
  }
}

// An insight view with the line of its own tasks. `files` states each
// station's files, for a crate whose tasks wait on each other there.
export function withLine({
  files,
  ...insight
}: Omit<CrateInsight, 'line'> & { files?: Partial<Record<StationId, string[][]>> }): CrateInsight {
  return { ...insight, line: servedLine(insight.tasks, files) }
}
