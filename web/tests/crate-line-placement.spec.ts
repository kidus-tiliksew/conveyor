// Where the crate line puts its blocks and what its signs say, from served
// values alone (component-crates rule 9; DEC-227(3); DEC-232(5)). It runs the
// page's own block cache, placement, and sign builder without a browser.
import { expect, test } from '@playwright/test'
import { completeLine, nextShown, nothingShown, type ShownLine } from '../src/components/crate/line-model'
import { fileSpots, layoutFor, lineSigns, place } from '../src/components/crate/line-placement'
import type { CrateInsight, CrateInsightTask, CrateTask } from '../src/lib/types'
import { distinctWords, servedLine } from './crate-line-fixtures'

// What the page's own fileSpots gave at commit e39438cf, before the server
// served the order: the files it worked out, and the places in them for the
// build station's length on a desktop and on a narrow screen. A place is
// [id, row, column]. Null means that the blocks do not stand in file.
type Spots = { gap: number; single: boolean; spots: Array<[string, number, number]> } | null
const row = (...ids: string[]) => ids.map((id, column): [string, number, number] => [id, 0, column])
const wide = 0.8999999999999999
const narrow = 0.7440000000000001
const cAB: Array<[string, number, number]> = [...row('c'), ['a', 1, 0], ['b', 1, 1]]
const cdAB: Array<[string, number, number]> = [...row('c', 'd'), ['a', 1, 0], ['b', 1, 1]]
const frozen: Array<{ name: string; files: string[][]; desktop: Spots; compact: Spots }> = [
  {
    name: 'cba / ab bc',
    files: [['a', 'b', 'c']],
    desktop: { gap: wide, single: true, spots: row('a', 'b', 'c') },
    compact: null,
  },
  { name: 'cba / none', files: [], desktop: null, compact: null },
  {
    name: 'acb / ab ac',
    files: [['a', 'c', 'b']],
    desktop: { gap: wide, single: true, spots: row('a', 'c', 'b') },
    compact: null,
  },
  {
    name: 'cab / ac bc',
    files: [['a', 'b', 'c']],
    desktop: { gap: wide, single: true, spots: row('a', 'b', 'c') },
    compact: null,
  },
  { name: 'dcba / ab ac bd cd', files: [['a', 'c', 'b', 'd']], desktop: null, compact: null },
  {
    name: 'cba / ab',
    files: [['c'], ['a', 'b']],
    desktop: { gap: wide, single: false, spots: cAB },
    compact: { gap: narrow, single: false, spots: cAB },
  },
  {
    name: 'dcba / ab cd',
    files: [
      ['c', 'd'],
      ['a', 'b'],
    ],
    desktop: { gap: wide, single: false, spots: cdAB },
    compact: { gap: narrow, single: false, spots: cdAB },
  },
  { name: 'cab / ab ba', files: [], desktop: null, compact: null },
  { name: 'a / aa', files: [], desktop: null, compact: null },
  { name: 'abcd / ab cd dc', files: [], desktop: null, compact: null },
  { name: 'ba / xa', files: [], desktop: null, compact: null },
  { name: 'dbca / ab bd cd', files: [['c', 'a', 'b', 'd']], desktop: null, compact: null },
]

function buildTask(id: string, waitsOn: string[] = []): CrateInsightTask {
  return {
    id,
    phase: 'building',
    station: 'build',
    base_branch: 'main',
    created_at: '2026-11-10T09:00:00Z',
    pull_request_opened_at: [],
    changes_requested_at: [],
    review_rounds: 0,
    merged_at: null,
    closed_at: null,
    depends_on: waitsOn.map((on) => ({ id: on, title: on, state: 'running', member: true, waiting: true })),
    wait_depth: waitsOn.length,
    waited_on_by: [],
  }
}

function insightOf(tasks: CrateInsightTask[], files: string[][]): CrateInsight {
  return { tasks, line: servedLine(tasks, { build: files }) } as CrateInsight
}

const rows = new Map<string, CrateTask>()

// Each block's place, rounded past the noise of the arithmetic.
function placesOf(shown: ShownLine, compact: boolean) {
  const places = place(shown.blocks, shown.files, layoutFor(compact), 0)
  return Object.fromEntries(
    [...places].map(([id, { position }]) => [id, position.toArray().map((value) => Number(value.toFixed(3)) + 0)]),
  )
}

test('served line placement and signs', () => {
  // The served file stands B ahead of A, against the link that has B wait on
  // A and against the task order. The placement follows the served file.
  const tasks = [buildTask('A'), buildTask('B', ['A'])]
  const first = nextShown(nothingShown, insightOf(tasks, [['B', 'A']]), rows)
  expect(placesOf(first, false)).toEqual({ B: [-0.85, 1.35, 0], A: [-1.75, 1.35, 0] })
  expect(placesOf(first, true)).toEqual({ B: [-0.63, 1.35, 0], A: [-1.374, 1.35, 0] })

  // A refetch with the same values keeps the shown blocks. A change of the
  // served order alone moves them, and so does a change of where a file ends.
  expect(nextShown(first, insightOf(structuredClone(tasks), [['B', 'A']]), rows)).toBe(first)
  const swapped = nextShown(first, insightOf(tasks, [['A', 'B']]), rows)
  expect(placesOf(swapped, false)).toEqual({ A: [-0.85, 1.35, 0], B: [-1.75, 1.35, 0] })
  expect(placesOf(swapped, true)).toEqual({ A: [-0.63, 1.35, 0], B: [-1.374, 1.35, 0] })
  const apart = nextShown(swapped, insightOf(tasks, [['A'], ['B']]), rows)
  expect(placesOf(apart, false)).toEqual({ A: [-0.85, 1.35, 0.36], B: [-0.85, 1.35, -0.36] })

  // The rows and columns of every frozen case, at both widths.
  const build = ([from, to]: [number, number]) => to - from
  for (const { name, files, desktop, compact } of frozen)
    for (const [width, length, want] of [
      ['desktop', build(layoutFor(false).zones.build), desktop],
      ['compact', build(layoutFor(true).zones.build), compact],
    ] as const) {
      const got = fileSpots(files, length)
      expect(
        got && { ...got, spots: got.spots.map((spot) => [spot.id, spot.row, spot.column]) },
        `${name} ${width}`,
      ).toEqual(want && { ...want, gap: expect.closeTo(want.gap, 9) })
    }
  // A file that does not fit the narrow belt leaves the task order: two
  // abreast, then stacked.
  const chain = [buildTask('c', ['b']), buildTask('b', ['a']), buildTask('a')]
  expect(placesOf(nextShown(nothingShown, insightOf(chain, [['a', 'b', 'c']]), rows), true)).toEqual({
    c: [-0.68, 1.35, 0.36],
    b: [-0.68, 1.35, -0.36],
    a: [-0.68, 1.97, 0.36],
  })

  // The sign states the served count and the served label, even where they
  // differ from the blocks at the station.
  const { stations } = servedLine(tasks, { build: [['A', 'B']] }, distinctWords)
  const served = stations.map((station) => (station.id === 'build' ? { ...station, count: 17 } : station))
  const signs = (compact: boolean) =>
    lineSigns(served, layoutFor(compact), compact).map((sign) => [sign.id, sign.label, sign.count])
  expect(swapped.blocks.filter((block) => block.station === 'build')).toHaveLength(2)
  expect(signs(false)).toEqual([
    ['intake', 'Dock', 0],
    ['plan', 'Sketch', 0],
    ['build', 'Forge', 17],
    ['review', 'Inspect', 0],
    ['gate', 'Finish', 0],
    ['crate', 'Landed', 0],
  ])
  expect(signs(true).map(([, label]) => label)).toEqual(['Dk', 'Sk', 'Fg', 'In', 'End', 'Ld'])

  // An answer that misses any value the line needs is no line.
  const whole = insightOf(tasks, [])
  expect(completeLine(whole)).toEqual(whole.line)
  for (const key of ['label', 'short_label', 'count', 'files', 'tone'] as const) {
    const partial = structuredClone(whole)
    delete (partial.line.stations[2] as Partial<CrateInsight['line']['stations'][number]>)[key]
    expect(completeLine(partial), `without ${key}`).toBeUndefined()
  }
  expect(completeLine({ ...whole, line: { ...whole.line, legend: [] } })).toBeUndefined()
  expect(completeLine({ ...whole, line: undefined } as unknown as CrateInsight)).toBeUndefined()
})
