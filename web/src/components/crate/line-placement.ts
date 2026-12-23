// Where the crate line's 3D scene puts each block and station sign, from
// served values alone: the tasks' order and stations, each station's files,
// and each station's label, count, and tone. It works out no count, name, or
// order (component-crates rule 9; DEC-227(3); DEC-232(5)). Only the scene
// loads this file, so three.js stays in the scene's chunk (DEC-227(2)).
import * as THREE from 'three'
import type { CrateLineStation, CratePhase, CrateStation } from '../../lib/types'
import type { LineBlock, LineStation, ShownLine } from './line-model'

const MODULE = 0.6
export const BELT_Y = 1.0

export type Zone = 'plan' | 'build' | 'review' | 'gate'
export const zones: Zone[] = ['plan', 'build', 'review', 'gate']

export interface Layout {
  beltFrom: number
  beltTo: number
  zones: Record<Zone, [number, number]>
  pallet: number
  crate: number
  crateSize: number
}

export function layoutFor(compact: boolean): Layout {
  const k = compact ? 0.56 : 1
  return {
    beltFrom: -5.9 * k,
    beltTo: 4.3 * k,
    zones: {
      plan: [-5.5 * k, -3.5 * k],
      build: [-2.9 * k, -0.5 * k],
      review: [0.1 * k, 2.3 * k],
      gate: [2.9 * k, 4.0 * k],
    },
    pallet: -5.9 * k - (compact ? 1.05 : 1.25),
    crate: 4.3 * k + (compact ? 1.5 : 1.75),
    crateSize: compact ? 2.1 : 2.5,
  }
}

export type Place = {
  position: THREE.Vector3
  kind: 'belt' | 'crate' | 'pallet' | 'aside'
  size: number
  tilt?: number
}

// Where every block sits. The blocks of a belt station that serves files
// stand in those files while the belt has room for them. Other belt blocks
// fill their zone from the end nearest the next station, two abreast, then
// stack, in the served task order. `merged` is the served number of tasks at
// the last station: the crate's grid grows with it.
export function place(
  blocks: LineBlock[],
  files: ShownLine['files'],
  layout: Layout,
  merged: number,
): Map<string, Place> {
  const places = new Map<string, Place>()
  const by = (station: CrateStation) => blocks.filter((block) => block.station === station)

  for (const zone of zones) {
    const [from, to] = layout.zones[zone]
    const columns = Math.max(1, Math.floor((to - from) / (MODULE + 0.16)))
    const here = by(zone)
    const inFile = fileSpots(files[zone] ?? [], to - from)
    if (inFile) {
      for (const spot of inFile.spots)
        places.set(spot.id, {
          kind: 'belt',
          size: MODULE,
          position: new THREE.Vector3(
            to - MODULE / 2 - 0.05 - spot.column * inFile.gap,
            BELT_Y + 0.05 + MODULE / 2,
            inFile.single ? 0 : spot.row === 0 ? 0.36 : -0.36,
          ),
        })
      continue
    }
    here.forEach((block, index) => {
      const perLayer = columns * 2
      const layer = Math.floor(index / perLayer)
      const slot = index % perLayer
      const column = Math.floor(slot / 2)
      const row = slot % 2
      places.set(block.id, {
        kind: 'belt',
        size: MODULE,
        position: new THREE.Vector3(
          to - MODULE / 2 - 0.1 - column * (MODULE + 0.16),
          BELT_Y + 0.05 + MODULE / 2 + layer * (MODULE + 0.02),
          row === 0 ? 0.36 : -0.36,
        ),
      })
    })
  }

  by('intake').forEach((block, index) => {
    const layer = Math.floor(index / 4)
    const slot = index % 4
    places.set(block.id, {
      kind: 'pallet',
      size: MODULE,
      position: new THREE.Vector3(
        layout.pallet + (slot % 2 === 0 ? -0.34 : 0.34),
        0.2 + MODULE / 2 + layer * (MODULE + 0.02),
        slot < 2 ? 0.34 : -0.34,
      ),
    })
  })

  // The crate packs a square grid that grows with what it holds.
  const grid = merged <= 18 ? 3 : merged <= 48 ? 4 : 5
  const inner = layout.crateSize - 0.34
  const cell = inner / grid
  const size = Math.min(MODULE, cell - 0.08)
  by('crate').forEach((block, index) => {
    const layer = Math.floor(index / (grid * grid))
    const slot = index % (grid * grid)
    places.set(block.id, {
      kind: 'crate',
      size,
      position: new THREE.Vector3(
        layout.crate - inner / 2 + cell / 2 + (slot % grid) * cell,
        0.2 + size / 2 + layer * (size + 0.03),
        inner / 2 - cell / 2 - Math.floor(slot / grid) * cell,
      ),
    })
  })

  // Closed tasks are set aside on the floor in front of the line.
  by('aside').forEach((block, index) => {
    places.set(block.id, {
      kind: 'aside',
      size: MODULE * 0.9,
      tilt: 0.5 + index * 0.9,
      position: new THREE.Vector3(layout.beltFrom + 0.7 + index * 0.95, MODULE * 0.45, 1.55),
    })
  })
  return places
}

// The places of one station's blocks in its served files. A file stands
// ahead toward the next station, first block first, and the files fill the
// belt's two rows, each file on the shorter row. The order is the server's
// (DEC-232(5)), and only the fit is worked out here, because it depends on
// the screen's width. Null when the station serves no file, or when the files
// do not fit it without stacking.
export function fileSpots(files: string[][], length: number) {
  if (files.length === 0) return null
  const used = [0, 0]
  const spots: Array<{ id: string; row: number; column: number }> = []
  for (const file of files) {
    const row = used[0] <= used[1] ? 0 : 1
    for (const id of file) spots.push({ id, row, column: used[row]++ })
  }
  const longest = Math.max(...used)
  const gap = longest > 1 ? Math.min(MODULE + 0.3, (length - MODULE) / (longest - 1)) : MODULE + 0.3
  if (gap < MODULE + 0.08) return null
  return { spots, gap, single: used[1] === 0 }
}

export interface LineSign {
  id: LineStation
  label: string
  count: number
  tone: CratePhase
  position: [number, number, number]
}

// The station signs: the served label, count, and tone of each station over
// its place on the line. A narrow screen shows the served short label.
export function lineSigns(stations: CrateLineStation[], layout: Layout, compact: boolean): LineSign[] {
  const middle = (zone: Zone) => (layout.zones[zone][0] + layout.zones[zone][1]) / 2
  // On a narrow screen the signs alternate between two heights, so
  // neighbours never cover each other.
  const over = (zone: Zone): LineSign['position'] => [
    middle(zone),
    BELT_Y + (compact && zones.indexOf(zone) % 2 === 0 ? 3.0 : 1.78),
    0,
  ]
  const positions: Record<LineStation, LineSign['position']> = {
    intake: [layout.pallet + (compact ? 0.25 : 0), 2.05, 0],
    plan: over('plan'),
    build: over('build'),
    review: over('review'),
    gate: over('gate'),
    crate: [layout.crate, compact ? BELT_Y + 3.0 : 2.7, 0],
  }
  return stations.map((station) => ({
    id: station.id,
    label: compact ? station.short_label : station.label,
    count: station.count,
    tone: station.tone,
    position: positions[station.id],
  }))
}
