import { ChevronRight } from 'lucide-react'
import type { KeyboardEvent } from 'react'
import type { RequirementSummary } from '../../lib/types'
import { cn } from '../../lib/utils'
import { documentMatchesQuery } from './document-search'
import { DocumentTreeItem } from './document-tree'

export interface RequirementNode {
  item: RequirementSummary
  children: RequirementNode[]
}

// Only a confirmed version places a requirement, so a draft never appears under
// the parent it proposes.
function confirmedParent(item: RequirementSummary) {
  return item.current_version ? item.requirement.parent_id : undefined
}

/**
 * Nests sorted live requirements under their confirmed parents. The input order
 * becomes the order of the siblings. Each item appears exactly once: one whose
 * parent is archived or missing stands at the top level, and so does one member
 * of a loop, which no valid corpus holds but an old answer could.
 */
export function buildRequirementTree(items: RequirementSummary[]): RequirementNode[] {
  const listed = new Set(items.map((item) => item.requirement.id))
  const top: RequirementSummary[] = []
  const below = new Map<string, RequirementSummary[]>()
  for (const item of items) {
    const parent = confirmedParent(item)
    if (!parent || !listed.has(parent)) top.push(item)
    else below.set(parent, [...(below.get(parent) ?? []), item])
  }
  const placed = new Set<string>()
  const place = (item: RequirementSummary): RequirementNode[] => {
    if (placed.has(item.requirement.id)) return []
    placed.add(item.requirement.id)
    return [{ item, children: (below.get(item.requirement.id) ?? []).flatMap(place) }]
  }
  return [...top, ...items].flatMap(place)
}

/** Keeps each match and the path above it, so a match never loses its place. */
export function searchRequirementTree(nodes: RequirementNode[], query: string): RequirementNode[] {
  if (!query.trim()) return nodes
  return nodes.flatMap((node) => {
    const children = searchRequirementTree(node.children, query)
    return children.length > 0 || documentMatchesQuery(node.item.requirement, query) ? [{ ...node, children }] : []
  })
}

/** The confirmed ancestors of a requirement, nearest first. */
export function requirementAncestors(items: RequirementSummary[], id: string) {
  const byId = new Map(items.map((item) => [item.requirement.id, item]))
  const ancestors: string[] = []
  let item = byId.get(id)
  while (item) {
    const parent = confirmedParent(item)
    if (!parent || parent === id || ancestors.includes(parent)) break
    ancestors.push(parent)
    item = byId.get(parent)
  }
  return ancestors
}

/** The requirements that can take this one as a child, by the confirmed tree. */
export function requirementParentChoices(items: RequirementSummary[], id?: string) {
  const below = new Map<string, string[]>()
  for (const item of items) {
    const parent = confirmedParent(item)
    if (parent) below.set(parent, [...(below.get(parent) ?? []), item.requirement.id])
  }
  // The set grows while the loop reads it, so it ends with the whole subtree.
  const subtree = new Set(id ? [id] : [])
  for (const member of subtree) for (const child of below.get(member) ?? []) subtree.add(child)
  return items
    .filter((item) => !item.requirement.archived && item.current_version && !subtree.has(item.requirement.id))
    .sort((left, right) => left.requirement.title.localeCompare(right.requirement.title, 'en'))
}

interface TreeProps {
  selectedId: string
  collapsed: ReadonlySet<string>
  /** Absent while a search shows every path open. */
  onToggle?: (id: string) => void
  onSelect: (id: string) => void
  attentionCount: (item: RequirementSummary) => number
}

export function RequirementTree({ nodes, ...props }: TreeProps & { nodes: RequirementNode[] }) {
  // A workspace without children keeps the plain list, with no empty column.
  const branching = nodes.some((node) => node.children.length > 0)
  return <RequirementLevel nodes={nodes} depth={0} branching={branching} {...props} />
}

function RequirementLevel({
  nodes,
  depth,
  branching,
  ...props
}: TreeProps & { nodes: RequirementNode[]; depth: number; branching: boolean }) {
  return (
    <ul
      aria-label={depth === 0 ? 'Requirement tree' : undefined}
      data-requirement-tree={depth === 0 ? '' : undefined}
      // Deep levels stop indenting, so a title keeps room to be read.
      className={cn('space-y-0.5', depth > 0 && depth < 6 && 'ml-3 border-l border-border pl-1')}
    >
      {nodes.map((node) => (
        <RequirementBranch key={node.item.requirement.id} node={node} depth={depth} branching={branching} {...props} />
      ))}
    </ul>
  )
}

function RequirementBranch({
  node,
  depth,
  branching,
  ...props
}: TreeProps & { node: RequirementNode; depth: number; branching: boolean }) {
  const { item, children } = node
  const { id, title } = item.requirement
  const { selectedId, collapsed, onToggle, onSelect, attentionCount } = props
  const open = !onToggle || !collapsed.has(id)
  const toggles = Boolean(onToggle && children.length > 0)
  const onKeyDown = (event: KeyboardEvent<HTMLElement>) => {
    const row = event.currentTarget
    const target = {
      ArrowDown: () => stepRow(row, 1),
      ArrowUp: () => stepRow(row, -1),
      ArrowRight: () => {
        if (children.length === 0) return
        if (toggles && !open) onToggle?.(id)
        else stepRow(row, 1)
      },
      ArrowLeft: () => {
        if (toggles && open) onToggle?.(id)
        else focusRow(row.closest('ul')?.closest('li')?.querySelector<HTMLElement>('[data-requirement-row]'))
      },
    }[event.key]
    if (!target || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return
    event.preventDefault()
    target()
  }
  return (
    <li>
      {/* biome-ignore lint/a11y/noStaticElementInteractions: the arrow keys extend the buttons inside this row */}
      <div data-requirement-row="" className="flex items-center" onKeyDown={onKeyDown}>
        {toggles ? (
          <button
            type="button"
            aria-expanded={open}
            aria-label={`${open ? 'Collapse' : 'Expand'} ${title}`}
            onClick={() => onToggle?.(id)}
            className="flex h-8 w-6 shrink-0 items-center justify-center rounded-md text-faint transition-colors hover:bg-surface hover:text-foreground pointer-coarse:h-10 pointer-coarse:w-8"
          >
            <ChevronRight aria-hidden="true" className={cn('size-3.5 transition-transform', open && 'rotate-90')} />
          </button>
        ) : (
          branching && <span aria-hidden="true" className="w-6 shrink-0 pointer-coarse:w-8" />
        )}
        <div data-requirement-title="" className="min-w-0 flex-1">
          <DocumentTreeItem
            label={title}
            meta={!item.current_version ? 'not yet confirmed' : undefined}
            attentionCount={attentionCount(item)}
            selected={selectedId === id}
            onClick={() => onSelect(id)}
          />
        </div>
      </div>
      {children.length > 0 && open && (
        <RequirementLevel nodes={children} depth={depth + 1} branching={branching} {...props} />
      )}
    </li>
  )
}

function focusRow(row: HTMLElement | null | undefined) {
  row?.querySelector<HTMLElement>('[data-requirement-title] button')?.focus()
}

function stepRow(row: HTMLElement, step: number) {
  const rows = [
    ...(row.closest('[data-requirement-tree]')?.querySelectorAll<HTMLElement>('[data-requirement-row]') ?? []),
  ]
  focusRow(rows[rows.indexOf(row) + step])
}
