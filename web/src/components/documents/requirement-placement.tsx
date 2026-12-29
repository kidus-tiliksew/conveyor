import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import type { ReactNode } from 'react'
import { fetchRequirements } from '../../lib/api'
import type { RequirementVersion } from '../../lib/types'
import { useWorkspaceSelection } from '../app-shell'

// The page, the dialogs and the Inbox read one list under one key, so a title
// needs no request of its own on the page.
export function requirementListQuery(workspace: string) {
  return {
    queryKey: ['requirements', workspace, { includeArchived: true }],
    queryFn: () => fetchRequirements(workspace, { includeArchived: true }),
    enabled: Boolean(workspace),
    staleTime: 60_000,
  }
}

type Placement = Partial<Pick<RequirementVersion, 'parent_id' | 'related_requirement_ids' | 'format'>>

export function parentChanged(before: Placement | undefined, after: Placement) {
  return (before?.parent_id ?? '') !== (after.parent_id ?? '')
}

function relatedChanges(before: Placement | undefined, after: Placement) {
  const old = before?.related_requirement_ids ?? []
  const next = after.related_requirement_ids ?? []
  return { added: next.filter((id) => !old.includes(id)), removed: old.filter((id) => !next.includes(id)) }
}

/** Whether two versions differ in something that their text does not show. */
export function placementChanged(before: Placement | undefined, after: Placement) {
  const { added, removed } = relatedChanges(before, after)
  return parentChanged(before, after) || added.length > 0 || removed.length > 0 || formatChanged(before, after)
}

function formatChanged(before: Placement | undefined, after: Placement) {
  return Boolean(before?.format && after.format && before.format !== after.format)
}

/** A requirement by title, linked to its page. It never reads its content. */
export function RequirementReference({ id }: { id: string }) {
  const { workspace } = useWorkspaceSelection()
  const { data } = useQuery(requirementListQuery(workspace))
  const item = data?.find((candidate) => candidate.requirement.id === id)
  if (data && !item) return <span className="break-words">{id} (unavailable)</span>
  const state = item?.requirement.archived ? 'archived' : item && !item.current_version ? 'not yet confirmed' : ''
  return (
    <span className="break-words">
      <Link
        to="/w/$workspaceId/requirements"
        params={{ workspaceId: workspace }}
        search={{ requirement: id }}
        title={id}
        className="font-medium text-primary hover:underline"
      >
        {item?.requirement.title ?? id}
      </Link>
      {state && ` (${state})`}
    </span>
  )
}

export function ParentReference({ id }: { id?: string }) {
  return id ? <RequirementReference id={id} /> : <span className="font-medium text-foreground">Top level</span>
}

/** Where the version puts the requirement, and what sits below it now. */
export function RequirementLinks({ id, version }: { id: string; version: RequirementVersion }) {
  const { workspace } = useWorkspaceSelection()
  const { data = [] } = useQuery(requirementListQuery(workspace))
  const children = data
    .filter((item) => item.current_version && !item.requirement.archived && item.requirement.parent_id === id)
    .map((item) => item.requirement.id)
  const related = version.related_requirement_ids ?? []
  return (
    <PlacementList label="Place in the tree" className="mb-6">
      <PlacementRow label="Parent">
        <ParentReference id={version.parent_id} />
      </PlacementRow>
      {children.length > 0 && (
        <PlacementRow label="Current children">
          <References ids={children} />
        </PlacementRow>
      )}
      {related.length > 0 && (
        <PlacementRow label="Related requirements">
          <References ids={related} />
        </PlacementRow>
      )}
    </PlacementList>
  )
}

/**
 * What a version changes beside its text. A move can leave every word the same,
 * so each surface that offers a confirm shows this above the text comparison.
 */
export function RequirementPlacementChange({
  before,
  after,
  className,
}: {
  before?: Placement
  after: Placement
  className?: string
}) {
  if (!placementChanged(before, after)) return null
  const { added, removed } = relatedChanges(before, after)
  return (
    <PlacementList label="Changes beside the text" className={className}>
      {parentChanged(before, after) && (
        <>
          {before && (
            <PlacementRow label="Parent before">
              <ParentReference id={before.parent_id} />
            </PlacementRow>
          )}
          <PlacementRow label={before ? 'Parent after' : 'Parent'}>
            <ParentReference id={after.parent_id} />
          </PlacementRow>
        </>
      )}
      {added.length > 0 && (
        <PlacementRow label="Related, added">
          <References ids={added} />
        </PlacementRow>
      )}
      {removed.length > 0 && (
        <PlacementRow label="Related, removed">
          <References ids={removed} />
        </PlacementRow>
      )}
      {formatChanged(before, after) && (
        <PlacementRow label="Format">
          {before?.format} → {after.format}
        </PlacementRow>
      )}
    </PlacementList>
  )
}

function References({ ids }: { ids: string[] }) {
  return (
    <ul className="space-y-1">
      {ids.map((id) => (
        <li key={id}>
          <RequirementReference id={id} />
        </li>
      ))}
    </ul>
  )
}

function PlacementList({
  label,
  className = '',
  children,
}: {
  label: string
  className?: string
  children: ReactNode
}) {
  return (
    <section
      aria-label={label}
      className={`rounded-lg border border-border bg-surface/40 px-4 py-3 text-sm ${className}`}
    >
      <dl className="grid gap-x-4 gap-y-2 sm:grid-cols-[9rem_minmax(0,1fr)]">{children}</dl>
    </section>
  )
}

function PlacementRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-xs leading-5 text-muted">{label}</dt>
      <dd className="min-w-0 max-sm:mb-1">{children}</dd>
    </>
  )
}
