import { Link } from '@tanstack/react-router'
import {
  BookOpenText,
  ChevronRight,
  CircleDot,
  Download,
  ExternalLink,
  FileBadge,
  FileCode2,
  FileText,
  FolderCode,
  Gavel,
  GitMerge,
  GitPullRequest,
  type LucideIcon,
  MessagesSquare,
  NotebookText,
  Package,
  RotateCw,
  Scale,
  Workflow,
  X,
} from 'lucide-react'
import { type ReactNode, type RefObject, useCallback, useEffect, useId, useRef, useState } from 'react'
import { downloadLineageEvidence, fetchLineageImpact, fetchRelatedLineage } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type {
  LineageImpact,
  LineageNode,
  LineageNodeType,
  RelatedGroup,
  RelatedItem,
  RelatedLineage,
  RelatedRootType,
} from '../../lib/types'
import { cn, fullTime } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Sheet } from '../ui/sheet'
import { Skeleton } from '../ui/skeleton'
import {
  countText,
  type Destination,
  furtherOutText,
  idleRead,
  isPending,
  listRows,
  nextRead,
  nodeKey,
  orderResultText,
  orderStageText,
  ordersText,
  orderTime,
  partialText,
  placeText,
  type ReadEvent,
  type ReadKind,
  type ReadState,
  type RelatedSection,
  readText,
  relatedSections,
  relationHeading,
  rowDestination,
  rowDetail,
  rowState,
  rowTitle,
  taskStateText,
  versionText,
} from './related'

/**
 * A corner affordance on task, requirement, System Design, and decision detail
 * opens the records related to the current one, grouped by how each relates to
 * it (`req-document-operating-surfaces` AC-3.1).
 *
 * Everything it shows comes from one related read. The server decides which
 * records relate, how many there are, and which are listed. The panel decides
 * the section order and the words, and it presents no relationship of its own
 * (AC-3.2; component-web-document-surfaces invariants 30 to 37).
 */
export function LineageExplorer({ type, id }: { type: RelatedRootType; id: string }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      {/* Below sm the trigger keeps its name but shows only the icon, so a
          long record title truncates beside it instead of being overdrawn by
          label text that cannot wrap (component-web-dashboard). */}
      <Button variant="ghost" size="sm" className="shrink-0" onClick={() => setOpen(true)}>
        <BookOpenText /> <span className="max-sm:sr-only">Knowledge explorer</span>
      </Button>
      {/* Mounted only once opened, so the read is on demand (REQ-3) and each
          opening makes a fresh one. */}
      {open && <KnowledgePanel type={type} id={id} onClose={() => setOpen(false)} />}
    </>
  )
}

// Every control is at least 44 px high with a coarse pointer.
const touchHeight = 'pointer-coarse:min-h-11'

function KnowledgePanel({ type, id, onClose }: { type: RelatedRootType; id: string; onClose: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const headingRef = useRef<HTMLHeadingElement>(null)
  return (
    <Sheet onClose={onClose} label="Knowledge explorer" width="w-full md:w-[26rem]">
      <header className="flex shrink-0 items-center gap-2 border-b border-border px-4 py-2.5">
        <BookOpenText className="size-4 text-primary" aria-hidden="true" />
        <h2 ref={headingRef} tabIndex={-1} className="mr-auto text-sm font-medium outline-none">
          Knowledge explorer
        </h2>
        <Button
          variant="ghost"
          size="icon"
          className="pointer-coarse:size-11"
          aria-label="Close Knowledge explorer"
          onClick={onClose}
        >
          <X />
        </Button>
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto px-4 pb-8 pt-4">
        {/* Another record or workspace starts over: the old content, its open
            lists, and its requests go at once. */}
        <RelatedRead
          key={JSON.stringify([workspace, type, id])}
          workspace={workspace}
          type={type}
          id={id}
          headingRef={headingRef}
        />
      </div>
    </Sheet>
  )
}

/**
 * One request owned by the component that shows it. The answer lives only as
 * long as that component, so nothing refetches it on focus or reconnect and a
 * new opening never shows an old answer. `nextRead` holds the rules.
 */
function useRead<T>(kind: ReadKind, request: (signal: AbortSignal) => Promise<T>) {
  const [state, setState] = useState<ReadState<T>>(idleRead)
  // The current state outside React's render, so two clicks in one frame send
  // one request.
  const live = useRef<ReadState<T>>(idleRead)
  const controller = useRef<AbortController>(null)
  const requestRef = useRef(request)
  requestRef.current = request

  const dispatch = useCallback((event: ReadEvent<T>) => {
    live.current = nextRead(live.current, event)
    setState(live.current)
  }, [])
  const ask = useCallback(() => {
    if (isPending(live.current)) return
    dispatch({ type: 'ask' })
    const { attempt } = live.current
    controller.current = new AbortController()
    requestRef.current(controller.current.signal).then(
      (data) => dispatch({ type: 'succeeded', attempt, data }),
      (error: unknown) => dispatch({ type: 'failed', attempt, error: errorMessage(error, readText[kind].fallback) }),
    )
  }, [dispatch, kind])
  useEffect(
    () => () => {
      controller.current?.abort()
      dispatch({ type: 'reset' })
    },
    [dispatch],
  )
  return { state, ask }
}

// A control that had focus can leave the page when its request settles or the
// record changes. Focus then moves to the heading of the same part.
function useKeptFocus(headingRef: RefObject<HTMLElement | null>, status: string) {
  useEffect(() => {
    if (!document.activeElement || document.activeElement === document.body) headingRef.current?.focus()
  }, [headingRef, status])
}

function RelatedRead({
  workspace,
  type,
  id,
  headingRef,
}: {
  workspace: string
  type: RelatedRootType
  id: string
  headingRef: RefObject<HTMLHeadingElement | null>
}) {
  const { state, ask } = useRead('related', (signal) => fetchRelatedLineage(workspace, type, id, signal))
  useKeptFocus(headingRef, state.status)
  useEffect(() => {
    // StrictMode mounts twice in development. The first mount is discarded
    // before this microtask runs, so it sends nothing.
    let discarded = false
    queueMicrotask(() => {
      if (!discarded) ask()
    })
    return () => {
      discarded = true
    }
  }, [ask])
  if (state.data) return <KnowledgeSections data={state.data} workspace={workspace} />
  if (state.error !== undefined)
    return <ReadFailure kind="related" message={state.error} retrying={isPending(state)} onRetry={ask} />
  return (
    <div className="space-y-3" role="status" aria-label={readText.related.loading}>
      <Skeleton className="h-20" />
      <Skeleton className="h-20" />
    </div>
  )
}

function ReadFailure({
  kind,
  message,
  retrying,
  onRetry,
}: {
  kind: ReadKind
  message: string
  retrying: boolean
  onRetry: () => void
}) {
  return (
    <div className="space-y-2">
      <p role="alert" className="text-sm text-failure [overflow-wrap:anywhere]">
        {message}
      </p>
      <Button variant="secondary" size="sm" className={touchHeight} disabled={retrying} onClick={onRetry}>
        <RotateCw /> {readText[kind][retrying ? 'retrying' : 'failed']}
      </Button>
    </div>
  )
}

function KnowledgeSections({ data, workspace }: { data: RelatedLineage; workspace: string }) {
  const sections = relatedSections(data.root, data.groups)
  if (sections.length === 0) return <p className="text-sm text-muted">Nothing is linked to this record yet.</p>
  return (
    <div className="space-y-6">
      {sections.map((section) => (
        <SectionView key={section.key} section={section} root={data.root} workspace={workspace} />
      ))}
    </div>
  )
}

function SectionView({ section, root, workspace }: { section: RelatedSection; root: LineageNode; workspace: string }) {
  const headingId = useId()
  const [group] = section.groups
  return (
    <section aria-labelledby={headingId}>
      <div className="flex items-baseline gap-2">
        <h3 id={headingId} className="text-sm font-semibold">
          {section.heading}
        </h3>
        {section.kind === 'direct' && <Count group={group} />}
      </div>
      {section.kind === 'direct' && <RowList group={group} label={section.heading} workspace={workspace} />}
      {section.kind === 'direct' &&
        group.relation === 'tasks' &&
        (root.type === 'requirement' || root.type === 'system_design') && (
          <ImpactView workspace={workspace} type={root.type} id={root.id} />
        )}
      {section.kind === 'delivery' && (
        <div className="mt-2 space-y-3">
          {section.groups.map((part) =>
            part.relation === 'work_orders' ? (
              <WorkOrders key={part.relation} group={part} workspace={workspace} />
            ) : (
              <DeliveryPart key={part.relation} group={part} root={root} workspace={workspace} />
            ),
          )}
        </div>
      )}
      {section.kind === 'further' && (
        <div className="mt-1">
          {section.groups.map((part) => (
            <FurtherOut
              key={`${part.relation}:${part.through ? nodeKey(part.through) : ''}`}
              group={part}
              root={root}
              workspace={workspace}
            />
          ))}
        </div>
      )}
    </section>
  )
}

function Count({ group }: { group: RelatedGroup }) {
  return (
    <span className="text-xs text-faint" data-count>
      {countText(group)}
    </span>
  )
}

function DeliveryPart({ group, root, workspace }: { group: RelatedGroup; root: LineageNode; workspace: string }) {
  const heading = relationHeading(group.relation, root)
  return (
    <div>
      <div className="flex items-baseline gap-2">
        <h4 className="text-xs font-medium text-muted">{heading}</h4>
        <Count group={group} />
      </div>
      <RowList group={group} label={heading} workspace={workspace} />
    </div>
  )
}

// The first rows of a list, and one control that reveals the other returned
// rows. The panel never asks for the rows that the read left out
// (invariant 36).
function RowList({ group, label, workspace }: { group: RelatedGroup; label: string; workspace: string }) {
  const [all, setAll] = useState(false)
  const { rows, control } = listRows(group, all)
  const partial = all || !control ? partialText(group) : ''
  return (
    <>
      <ul aria-label={label} className="mt-1">
        {rows.map((item) => (
          <li key={nodeKey(item.node)}>
            <RelatedRow relation={group.relation} item={item} workspace={workspace} />
          </li>
        ))}
      </ul>
      {partial && <p className="mt-1 text-xs text-muted">{partial}</p>}
      {control && (
        <Button
          variant="ghost"
          size="sm"
          className={cn('-ml-2.5 mt-1 flex text-primary hover:text-primary', touchHeight)}
          aria-expanded={all}
          onClick={() => setAll(!all)}
        >
          {control}
        </Button>
      )}
    </>
  )
}

// ---- Rows --------------------------------------------------------------------

const kindIcons: Partial<Record<LineageNodeType, LucideIcon>> = {
  task: CircleDot,
  blueprint: NotebookText,
  planning_session: MessagesSquare,
  planning_bundle: Package,
  requirement: Workflow,
  system_design: FileCode2,
  reference_document: FileText,
  decision: Scale,
  repository_path: FolderCode,
  pull_request: GitPullRequest,
  commit_range: GitMerge,
  verdict: Gavel,
  evidence: FileBadge,
}

// The last column is as wide as its text needs, so a version and a state stay on
// one line. Only text wider than 60% of the row, such as a long unknown state,
// wraps there.
const rowClassName = cn(
  '-mx-2 grid w-[calc(100%+1rem)] grid-cols-[auto_minmax(0,1fr)_fit-content(60%)] gap-x-2.5 rounded-md px-2 py-1.5 text-left text-sm',
  touchHeight,
)
const linkClassName = 'transition-colors hover:bg-raised focus-visible:-outline-offset-2'

function RelatedRow({ relation, item, workspace }: { relation: string; item: RelatedItem; workspace: string }) {
  const { node } = item
  const Icon = kindIcons[node.type] ?? FileText
  const title = rowTitle(node)
  const detail = rowDetail(relation, item)
  const version = versionText(item)
  const state = rowState(node)
  const destination = rowDestination(item)
  return (
    <RowLink destination={destination} workspace={workspace} className={rowClassName}>
      <Icon className="mt-[3px] size-3.5 text-faint" aria-hidden="true" />
      <span className="min-w-0">
        <span className="line-clamp-2 [overflow-wrap:anywhere]" title={title.full}>
          {title.id && <span className="font-medium">{title.id}</span>}
          {title.id && title.text ? ' ' : ''}
          {title.text}
          {title.rest && <span className="text-muted">{title.rest}</span>}
        </span>
        {detail && <span className="block text-xs text-faint [overflow-wrap:anywhere]">{detail}</span>}
        {destination.type === 'unavailable' && <span className="block text-xs text-faint">{destination.reason}</span>}
      </span>
      <span className="flex min-h-5 items-center self-start gap-2 text-xs text-faint">
        {version && <span className="shrink-0 whitespace-nowrap">{version}</span>}
        {state &&
          (state.badge ? (
            <Badge variant={state.badge} className="whitespace-normal [overflow-wrap:anywhere]">
              {state.text}
            </Badge>
          ) : (
            <span className="[overflow-wrap:anywhere]" data-state>
              {state.text}
            </span>
          ))}
        {destination.type === 'external' && (
          <>
            <ExternalLink className="size-3" aria-hidden="true" />
            <span className="sr-only">Opens on GitHub</span>
          </>
        )}
      </span>
    </RowLink>
  )
}

function RowLink({
  destination,
  workspace,
  className,
  children,
}: {
  destination: Destination
  workspace: string
  className: string
  children: ReactNode
}) {
  const linked = cn(className, linkClassName)
  switch (destination.type) {
    case 'task':
      return (
        <Link
          to="/w/$workspaceId/tasks/$taskId/full"
          params={{ workspaceId: workspace, taskId: destination.taskId }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'blueprint':
      return (
        <Link
          to="/w/$workspaceId/blueprints/$taskId"
          params={{ workspaceId: workspace, taskId: destination.taskId }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'planning':
      return (
        <Link
          to="/w/$workspaceId/planning"
          params={{ workspaceId: workspace }}
          search={{ session: destination.session }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'requirement':
      return (
        <Link
          to="/w/$workspaceId/requirements"
          params={{ workspaceId: workspace }}
          search={{ requirement: destination.id, ...(destination.target ? { target: destination.target } : {}) }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'design':
      return (
        <Link
          to="/w/$workspaceId/system-design"
          params={{ workspaceId: workspace }}
          search={{ document: destination.id, ...(destination.target ? { target: destination.target } : {}) }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'reference':
      return (
        <Link
          to="/w/$workspaceId/requirements"
          params={{ workspaceId: workspace }}
          hash={destination.hash}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'decision':
      return (
        <Link
          to="/w/$workspaceId/decisions/$decisionId"
          params={{ workspaceId: workspace, decisionId: destination.id }}
          className={linked}
        >
          {children}
        </Link>
      )
    case 'external':
      return (
        <a href={destination.href} target="_blank" rel="noopener noreferrer" className={linked}>
          {children}
        </a>
      )
    case 'evidence':
      return (
        <EvidenceRow artifactId={destination.artifactId} workspace={workspace} className={linked}>
          {children}
        </EvidenceRow>
      )
    case 'unavailable':
      return (
        <div className={className} data-destination="none">
          {children}
        </div>
      )
  }
}

// Evidence is an artifact behind the authenticated API, so the row downloads it
// through a same-origin read that names the workspace. The control stays
// focusable while it waits, so a keyboard reader keeps their place.
function EvidenceRow({
  artifactId,
  workspace,
  className,
  children,
}: {
  artifactId: string
  workspace: string
  className: string
  children: ReactNode
}) {
  const { state, ask } = useRead('download', async (signal) => {
    await downloadLineageEvidence(workspace, artifactId, signal)
    return true
  })
  const pending = isPending(state)
  return (
    <>
      <button type="button" className={className} aria-disabled={pending} onClick={ask}>
        {children}
        <span className="col-start-2 flex items-center gap-1 text-xs text-muted">
          <Download className="size-3" aria-hidden="true" /> {readText.download[state.status]}
        </span>
      </button>
      {state.status === 'failed' && (
        <p role="alert" className="pb-1 pl-6 text-xs text-failure [overflow-wrap:anywhere]">
          {state.error}
        </p>
      )}
    </>
  )
}

// ---- Collapsed lists ---------------------------------------------------------

function Disclosure({ line, result, children }: { line: ReactNode; result?: string; children: ReactNode }) {
  const [open, setOpen] = useState(false)
  const contentId = useId()
  return (
    <div>
      <button
        type="button"
        className={cn(rowClassName, linkClassName)}
        aria-expanded={open}
        aria-controls={open ? contentId : undefined}
        onClick={() => setOpen(!open)}
      >
        <ChevronRight
          className={cn('mt-[3px] size-3.5 text-faint transition-transform', open && 'rotate-90')}
          aria-hidden="true"
        />
        <span className="min-w-0 [overflow-wrap:anywhere]">{line}</span>
        {result && (
          <span className="flex min-h-5 items-center self-start text-xs text-faint [overflow-wrap:anywhere]">
            {result}
          </span>
        )}
      </button>
      {open && (
        <div id={contentId} className="mb-2 ml-1.5 border-l border-border pl-4">
          {children}
        </div>
      )}
    </div>
  )
}

function FurtherOut({ group, root, workspace }: { group: RelatedGroup; root: LineageNode; workspace: string }) {
  const { text, names } = furtherOutText(group, root)
  return (
    <Disclosure
      line={
        <>
          {text}
          {names && <span className="text-muted">: {names}</span>}
        </>
      }
    >
      <RowList group={group} label={text} workspace={workspace} />
    </Disclosure>
  )
}

// One collapsed line that opens to every returned order, oldest first. The
// read returns the newest first, so its first item holds the newest result.
function WorkOrders({ group, workspace }: { group: RelatedGroup; workspace: string }) {
  const partial = partialText(group)
  return (
    <Disclosure line={ordersText(group)} result={orderResultText(group.items[0])}>
      <ol aria-label="Work orders, oldest first">
        {[...group.items].reverse().map((item) => (
          <li key={nodeKey(item.node)}>
            <WorkOrderRow item={item} workspace={workspace} />
          </li>
        ))}
      </ol>
      {partial && <p className="mt-1 text-xs text-muted">{partial}</p>}
    </Disclosure>
  )
}

function WorkOrderRow({ item, workspace }: { item: RelatedItem; workspace: string }) {
  const destination = rowDestination(item)
  const time = orderTime(item)
  const place = placeText(item.verdict)
  return (
    <RowLink
      destination={destination}
      workspace={workspace}
      className={cn(rowClassName, 'grid-cols-[minmax(0,1fr)_fit-content(60%)]')}
    >
      <span className="min-w-0 [overflow-wrap:anywhere]">{orderStageText(item)}</span>
      <span className="flex min-h-5 items-center self-start text-xs text-muted [overflow-wrap:anywhere]">
        {orderResultText(item)}
      </span>
      {(place || time) && (
        <span className="col-span-2 text-xs text-faint">
          {place}
          {place && time ? ' · ' : ''}
          {time && <time dateTime={time}>{fullTime(time)}</time>}
        </span>
      )}
      {destination.type === 'unavailable' && (
        <span className="col-span-2 text-xs text-faint">{destination.reason}</span>
      )}
    </RowLink>
  )
}

// ---- Impact ------------------------------------------------------------------

const versionStatusLabels: Record<string, string> = {
  current: 'current',
  superseded: 'superseded',
  proposed: 'proposed',
  dismissed: 'dismissed',
}

function versionStatusText(status?: string) {
  if (!status) return 'status not returned'
  return versionStatusLabels[status] ?? status.replaceAll('_', ' ')
}

const impactReasonLabels: Record<string, string> = {
  versions: 'the version limit',
  tasks: 'the task limit',
  version_edges: 'the version-edge limit',
  merged_ranges: 'the merged-range limit',
}

// The impact read's "merged on an older version" view, inside the task list of
// a requirement or System Design and read only when asked for (invariant 37).
// Its failure stays here and leaves the list as it was.
function ImpactView({ workspace, type, id }: { workspace: string; type: 'requirement' | 'system_design'; id: string }) {
  const headingRef = useRef<HTMLHeadingElement>(null)
  const { state, ask } = useRead('impact', (signal) => fetchLineageImpact(workspace, type, id, signal))
  useKeptFocus(headingRef, state.status)
  if (state.status === 'idle') {
    return (
      <Button variant="ghost" size="sm" className={cn('-ml-2.5 mt-1 flex', touchHeight)} onClick={ask}>
        {readText.impact.idle}
      </Button>
    )
  }
  return (
    <section aria-label="Merged on an older version" className="mt-3 border-l border-border pl-3 text-xs">
      <h4 ref={headingRef} tabIndex={-1} className="font-medium text-muted outline-none">
        Merged on an older version
      </h4>
      {state.status === 'loading' && (
        <p role="status" className="mt-1 text-muted">
          {readText.impact.loading}
        </p>
      )}
      {state.error !== undefined && (
        <ReadFailure kind="impact" message={state.error} retrying={isPending(state)} onRetry={ask} />
      )}
      {state.data && <ImpactItems impact={state.data} workspace={workspace} />}
    </section>
  )
}

function ImpactItems({ impact, workspace }: { impact: LineageImpact; workspace: string }) {
  const reasons = impact.exhaustion_reasons ?? []
  return (
    <>
      {impact.items.length === 0 ? (
        <p className="mt-1 text-muted">No merged work was built on an older version.</p>
      ) : (
        <ul aria-label="Merged on an older version" className="mt-1">
          {impact.items.map((item) => (
            <li key={`${item.task.id}:${item.version ?? ''}:${item.created_by_event_id}`}>
              <Link
                to="/w/$workspaceId/tasks/$taskId/full"
                params={{ workspaceId: workspace, taskId: item.task.id }}
                className={cn('-mx-1 block rounded-md px-1 py-1 pointer-coarse:py-2', touchHeight, linkClassName)}
              >
                <span className="line-clamp-2 [overflow-wrap:anywhere]" title={item.task.label?.trim() || item.task.id}>
                  {item.task.label?.trim() || item.task.id}
                </span>
                <span className="block text-faint [overflow-wrap:anywhere]">
                  {item.version ? `v${item.version} ${versionStatusText(item.version_status)}` : 'version not recorded'}
                  {' · '}
                  {taskStateText(item.task_state)}
                </span>
              </Link>
            </li>
          ))}
        </ul>
      )}
      {impact.total > impact.items.length && (
        <p className="mt-1 text-muted">{`Showing ${impact.items.length} of ${impact.total}.`}</p>
      )}
      {impact.truncated && (
        <p className="mt-1 text-muted [overflow-wrap:anywhere]">
          {`The impact read was bounded by ${
            reasons.length > 0
              ? reasons.map((reason) => impactReasonLabels[reason] ?? reason).join(' and ')
              : 'its budget'
          }.`}
        </p>
      )}
    </>
  )
}
