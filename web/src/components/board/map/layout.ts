// ELK's layered and rectangle-packing layouts, run in a web worker so a few
// hundred tasks never stall the page (DEC-276).
import ELK, { type ELK as ElkApi, type ElkNode } from 'elkjs/lib/elk-api'
import workerUrl from 'elkjs/lib/elk-worker.min.js?url'
import { adoptLayoutWorker } from './layout-worker'

export const CARD_WIDTH = 264
export const CARD_HEIGHT = 80
export const HUB_WIDTH = 300
export const HUB_HEIGHT = 132

// ELK answers each layout through its worker. A worker that fails to load or
// dies answers nothing, so its error event rejects every layout in flight and
// the next layout starts a fresh worker (component-web-task-surfaces, Board
// map Layout failure). The first engine adopts the worker the Board started
// when it asked for the map's chunk (layout-worker.ts).
let engine: { elk: ElkApi; failed: Promise<never> } | undefined

function layoutEngine() {
  if (engine) return engine
  let fail: (reason: Error) => void = () => undefined
  const failed = new Promise<never>((_, reject) => {
    fail = reject
  })
  // A failure no layout is waiting on is not an unhandled rejection.
  failed.catch(() => undefined)
  const current = {
    elk: new ELK({
      workerUrl,
      workerFactory: (url) => {
        const worker = adoptLayoutWorker(url as string)
        worker.addEventListener('error', (event) => {
          if (engine === current) engine = undefined
          worker.terminate()
          fail(new Error(event.message || 'The layout worker stopped.'))
        })
        return worker
      },
    }),
    failed,
  }
  engine = current
  return current
}

function runLayout<T extends ElkNode>(graph: T) {
  const { elk, failed } = layoutEngine()
  return Promise.race([elk.layout(graph), failed])
}

// The worker starts when the map's code loads, and a two-node layout compiles
// its layered code, so the first real layout does not wait for either. Its
// failure surfaces on the first real layout instead.
runLayout({
  id: 'warm',
  layoutOptions: { 'elk.algorithm': 'layered', 'elk.layered.nodePlacement.strategy': 'NETWORK_SIMPLEX' },
  children: [
    { id: 'a', width: CARD_WIDTH, height: CARD_HEIGHT },
    { id: 'b', width: CARD_WIDTH, height: CARD_HEIGHT },
  ],
  edges: [{ id: 'a->b', sources: ['a'], targets: ['b'] }],
}).catch(() => undefined)

export interface LayoutEdge {
  id: string
  source: string
  target: string
}

interface LayoutNode {
  id: string
  width: number
  height: number
}

export async function layoutGraph(nodes: LayoutNode[], edges: LayoutEdge[], direction: 'RIGHT' | 'DOWN' = 'RIGHT') {
  // Tasks joined by a dependency come first: they are what this view is for,
  // and unrelated tasks should not push them to the far end of the canvas.
  const linked = new Set(edges.flatMap((edge) => [edge.source, edge.target]))
  const ordered = [...nodes.filter((node) => linked.has(node.id)), ...nodes.filter((node) => !linked.has(node.id))]
  const result = await runLayout({
    id: 'root',
    layoutOptions: {
      'elk.algorithm': 'layered',
      'elk.direction': direction,
      'elk.layered.spacing.nodeNodeBetweenLayers': direction === 'DOWN' ? '56' : '64',
      'elk.spacing.edgeNode': '16',
      'elk.spacing.nodeNode': '18',
      'elk.layered.nodePlacement.strategy': 'NETWORK_SIMPLEX',
      'elk.layered.crossingMinimization.strategy': 'LAYER_SWEEP',
      'elk.layered.considerModelOrder.strategy': 'NODES_AND_EDGES',
      'elk.separateConnectedComponents': 'true',
      'elk.spacing.componentComponent': '72',
      'elk.aspectRatio': '1.6',
    },
    children: ordered,
    edges: edges.map((edge) => ({ id: edge.id, sources: [edge.source], targets: [edge.target] })),
  })
  const positions = new Map<string, { x: number; y: number }>()
  for (const child of result.children ?? []) positions.set(child.id, { x: child.x ?? 0, y: child.y ?? 0 })
  return positions
}

interface ClusterInput {
  id: string
  hubId?: string
  taskIds: string[]
  edges: LayoutEdge[]
}

export const CLUSTER_HEADER = 72
// The padding below a requirement's node: the insight toolbar hangs 10px
// below the node and is about 40px tall (feature-requirement-insights RI-7).
const HUB_FOOT = 76
// The narrowest frame still holds its header's title and open count.
const FRAME_MIN_WIDTH = 560
const FRAME_GAP = 96
const FRAME_PADDING = 24
const CANVAS_ASPECT = 1.7
const FRAME_PREFIX = 'frame:'
const FRAME_SIDE = 32
const CARD_GAP = 18

export interface Rect {
  x: number
  y: number
  width: number
  height: number
}

// The map's request in flight, by key. MapView requests its layout while it
// renders, so the request leaves before React Flow mounts; a second request
// for the same key, such as StrictMode's second render, reuses it, and a
// rejected layout leaves the cache (req-board-map AC-3.2).
let requested: { key: string; layout: ReturnType<typeof placeClusters> } | undefined

// The map: each document's tasks flow top to bottom into its hub, and the
// frames are placed in the order given (req-board-map AC-1.3). The key names
// the clusters laid out and the Retry attempt.
export function layoutClusters(key: string, clusters: ClusterInput[]) {
  if (requested?.key === key) return requested.layout
  const entry = { key, layout: placeClusters(clusters) }
  requested = entry
  entry.layout.catch(() => {
    if (requested === entry) requested = undefined
  })
  return entry.layout
}

// Rows in the given order, left to right and top to bottom, each frame or card
// at its row's top edge: ELK sorts nothing by size, compacts nothing into an
// earlier row, and stretches nothing to fill a gap.
const ROWS_IN_ORDER = {
  'elk.algorithm': 'rectpacking',
  'elk.separateConnectedComponents': 'false',
  'elk.aspectRatio': `${CANVAS_ASPECT}`,
  'elk.rectpacking.orderBySize': 'false',
  'elk.rectpacking.packing.strategy': 'SIMPLE',
  'elk.rectpacking.whiteSpaceElimination.strategy': 'NONE',
  'elk.rectpacking.widthApproximation.lastPlaceShift': 'true',
}

// A group with no links between its tasks has nothing for a layered layout to
// show, and one long row shrinks the whole map to fit it. Its cards wrap into a
// grid close to the canvas's own shape instead.
function isGrid(cluster: ClusterInput) {
  return !cluster.hubId && cluster.edges.length === 0 && cluster.taskIds.length > 4
}

// The width a grid's cards wrap at; ELK places the cards and sizes the frame.
function gridWidth(count: number) {
  const columns = Math.ceil(Math.sqrt(count * 1.4))
  return columns * (CARD_WIDTH + CARD_GAP) - CARD_GAP
}

function gridOptions(cluster: ClusterInput) {
  return {
    ...ROWS_IN_ORDER,
    'elk.padding': `[top=${CLUSTER_HEADER},left=${FRAME_SIDE},bottom=${FRAME_SIDE},right=${FRAME_SIDE}]`,
    'elk.spacing.nodeNode': `${CARD_GAP}`,
    'elk.rectpacking.widthApproximation.strategy': 'TARGET_WIDTH',
    'elk.rectpacking.widthApproximation.targetWidth': `${gridWidth(cluster.taskIds.length)}`,
  }
}

function layeredOptions(cluster: ClusterInput) {
  return {
    'elk.algorithm': 'layered',
    'elk.direction': 'DOWN',
    // A requirement's group keeps room below its node for the insight
    // toolbar, so the frame border passes below the pill.
    'elk.padding': `[top=${CLUSTER_HEADER},left=${FRAME_SIDE},bottom=${cluster.hubId ? HUB_FOOT : FRAME_SIDE},right=${FRAME_SIDE}]`,
    'elk.layered.spacing.nodeNodeBetweenLayers': '56',
    'elk.spacing.nodeNode': `${CARD_GAP}`,
    'elk.layered.nodePlacement.strategy': 'NETWORK_SIMPLEX',
    // Without a requirement's node, unrelated tasks wrap into rows instead
    // of one long line that shrinks the whole map to fit it.
    'elk.separateConnectedComponents': cluster.hubId ? 'false' : 'true',
    ...(cluster.hubId ? {} : { 'elk.aspectRatio': '1.6', 'elk.spacing.componentComponent': `${CARD_GAP}` }),
    'elk.nodeSize.constraints': 'MINIMUM_SIZE',
    'elk.nodeSize.minimum': `(${FRAME_MIN_WIDTH}, 0)`,
    'elk.contentAlignment': 'H_CENTER V_TOP',
  }
}

// The worker sizes every group and places the frames in one answer; the page
// only reads the positions (DEC-276; component-web-task-surfaces).
async function placeClusters(clusters: ClusterInput[]) {
  const result = await runLayout({
    id: 'root',
    layoutOptions: {
      ...ROWS_IN_ORDER,
      'elk.padding': `[top=${FRAME_PADDING},left=${FRAME_PADDING},bottom=${FRAME_PADDING},right=${FRAME_PADDING}]`,
      'elk.spacing.nodeNode': `${FRAME_GAP}`,
    },
    children: clusters.map((cluster) => ({
      id: `${FRAME_PREFIX}${cluster.id}`,
      layoutOptions: isGrid(cluster) ? gridOptions(cluster) : layeredOptions(cluster),
      children: [
        ...cluster.taskIds.map((id) => ({ id, width: CARD_WIDTH, height: CARD_HEIGHT })),
        ...(cluster.hubId ? [{ id: cluster.hubId, width: HUB_WIDTH, height: HUB_HEIGHT }] : []),
      ],
      edges: cluster.edges.map((edge) => ({ id: edge.id, sources: [edge.source], targets: [edge.target] })),
    })),
  })
  const positions = new Map<string, { x: number; y: number }>()
  const frames = new Map<string, Rect>()
  for (const child of result.children ?? []) {
    const frame = placed(child)
    frames.set(child.id.slice(FRAME_PREFIX.length), frame)
    for (const node of child.children ?? []) {
      const { x, y } = placed(node)
      positions.set(node.id, { x: frame.x + x, y: frame.y + y })
    }
  }
  // An answer that leaves out a group or a node is a failed layout.
  for (const cluster of clusters)
    if (
      !frames.has(cluster.id) ||
      !cluster.taskIds.every((id) => positions.has(id)) ||
      (cluster.hubId && !positions.has(cluster.hubId))
    )
      throw incompleteLayout()
  return { positions, frames }
}

function placed({ x, y, width, height }: ElkNode): Rect {
  if (x === undefined || y === undefined || width === undefined || height === undefined) throw incompleteLayout()
  return { x, y, width, height }
}

function incompleteLayout() {
  return new Error('The layout worker answered without every position.')
}
