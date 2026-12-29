import { Link, useParams } from '@tanstack/react-router'
import { ArrowLeft, ChevronDown, ChevronUp } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { useWorkspaceSelection } from '../components/app-shell'
import { useCanonicalBlueprintRedirect } from '../components/blueprint/use-blueprint-route'
import { LineageExplorer } from '../components/lineage/lineage-explorer'
import { DecisionModeSection } from '../components/settings/decision-mode'
import { AttachmentsCard } from '../components/task/attachments-card'
import { NextActionCard } from '../components/task/next-action-card'
import { isReviewable } from '../components/task/review-panel'
import { SectionHeading } from '../components/task/section-heading'
import { TaskActivityTabs, useTaskActivityView } from '../components/task/task-activity-tabs'
import { TaskContextCard } from '../components/task/task-context-card'
import { TaskDecisions } from '../components/task/task-decisions'
import { TaskAgentPrompt, TaskDependencies, TaskFacts, TaskIdentity } from '../components/task/task-header'
import { TaskControlsPlaceholder, TaskLoadError } from '../components/task/task-load-error'
import { TaskPlanSection } from '../components/task/task-plan-section'
import { useTaskDetail, useTaskOrder } from '../components/task/use-task-detail'
import { Button } from '../components/ui/button'
import { Skeleton } from '../components/ui/skeleton'
import type { ActivityItem } from '../lib/types'
import { cn } from '../lib/utils'

// The header stays fixed. Task content scrolls below it in the sheet's reading
// order.
export function TaskFullPage() {
  const { workspace } = useWorkspaceSelection()
  const { taskId } = useParams({ from: '/w/$workspaceId/tasks/$taskId/full' })
  const { data: item, isLoading, error, refetch, isFetching } = useTaskDetail(taskId)
  const { previousId, nextId, windowEdge } = useTaskOrder(taskId)
  // A blueprint anchor has one home, and it is not this page.
  const redirecting = useCanonicalBlueprintRedirect(item?.task)
  // Gate tasks open scrolled down to the gate, so the bar takes over naming the
  // task whenever the page heading is out of view.
  const [heading, setHeading] = useState<HTMLHeadingElement | null>(null)
  const [headingHidden, setHeadingHidden] = useState(false)
  useEffect(() => {
    setHeadingHidden(false)
    if (!heading) return
    const observer = new IntersectionObserver(([entry]) => setHeadingHidden(!entry.isIntersecting))
    observer.observe(heading)
    return () => observer.disconnect()
  }, [heading])
  const barTitle = headingHidden ? item?.task.title : undefined

  return (
    <div className="flex h-full flex-col">
      <header className="pointer-coarse:[&_button]:min-h-10 pointer-coarse:[&_button]:min-w-10 flex shrink-0 flex-wrap items-center gap-1 border-b border-border px-4 py-2.5">
        <Link
          to="/w/$workspaceId/tasks/$taskId"
          params={{ workspaceId: workspace, taskId }}
          aria-label="Back to Tasks"
          className="shrink-0"
        >
          <Button variant="ghost" size="icon" tabIndex={-1}>
            <ArrowLeft />
          </Button>
        </Link>
        {/* Tasks stands alone until the heading leaves view. A phone then shows
            only the title. */}
        <nav aria-label="Breadcrumb" className="flex min-w-0 flex-1 basis-0 items-center gap-1.5 text-sm text-muted">
          <span className={cn('shrink-0', barTitle && 'max-sm:hidden')}>Tasks</span>
          {barTitle && (
            <>
              <span aria-hidden className="shrink-0 text-edge max-sm:hidden">
                /
              </span>
              <span
                className="min-w-0 truncate font-medium text-foreground"
                title={barTitle}
                aria-current="page"
                data-breadcrumb-title
              >
                {barTitle}
              </span>
            </>
          )}
        </nav>
        {/* Until a task is loaded (a pending first read, a 404, or another
            failure) there is no lineage and no Board neighbour to offer, so the
            header keeps only the way out; a pending read reserves the
            controls' space so nothing moves when the task arrives. The explorer
            is the corner affordance REQ-3 asks for. */}
        {item ? (
          <LineageExplorer type="task" id={taskId} />
        ) : (
          error == null && <TaskControlsPlaceholder part="explorer" />
        )}
        {/* The Board-window note is Board context, not a task control, so it
            shows in every state and never shifts the controls when they arrive. */}
        {windowEdge && (
          // Below sm the note takes its own line under the controls so it
          // never squeezes the title out of the header.
          <span
            className="max-w-56 text-right text-[11px] leading-4 text-faint max-sm:order-last max-sm:max-w-none max-sm:basis-full max-sm:text-left"
            role="note"
          >
            {windowEdge}
          </span>
        )}
        {item ? (
          <>
            <FullNavButton targetId={previousId} label="Previous task" icon={<ChevronUp />} />
            <FullNavButton targetId={nextId} label="Next task" icon={<ChevronDown />} />
          </>
        ) : (
          error == null && <TaskControlsPlaceholder part="navigation" />
        )}
      </header>
      {(isLoading || redirecting) && (
        <div className="space-y-3 px-6 py-6">
          <Skeleton className="h-24" />
          <Skeleton className="h-64" />
        </div>
      )}
      {error != null && !item && <TaskLoadError error={error} retrying={isFetching} onRetry={() => void refetch()} />}
      {item && !redirecting && <FullBody item={item} headingRef={setHeading} />}
    </div>
  )
}

function FullNavButton({ targetId, label, icon }: { targetId?: string; label: string; icon: React.ReactNode }) {
  const { workspace } = useWorkspaceSelection()
  if (!targetId) {
    return (
      <Button variant="ghost" size="icon" className="shrink-0" aria-label={label} disabled>
        {icon}
      </Button>
    )
  }
  return (
    <Link
      to="/w/$workspaceId/tasks/$taskId/full"
      params={{ workspaceId: workspace, taskId: targetId }}
      aria-label={label}
      className="shrink-0"
    >
      <Button variant="ghost" size="icon" tabIndex={-1}>
        {icon}
      </Button>
    </Link>
  )
}

// The reading column keeps a measure of about 760 px however wide the page is.
const readingMeasure = 'w-full min-w-0 lg:mx-auto lg:max-w-[47.5rem]'

// The visible gap between the two rail groups is 1.25rem. The lower group keeps
// the last 0.5rem of it as its own padding, so a focus outline on its first
// control is not clipped once the group scrolls.
const railGap = 12
// The page padding below the last rail group.
const railEnd = 24

// Both rail groups share one grid area, so CSS alone cannot place the lower
// group under the upper one or share the visible height between them. This
// measures the content inside each group, never the capped box around it, so a
// cap cannot change its own input. A layout effect sets the values before the
// first paint.
function useRailGroups() {
  const contentRef = useRef<HTMLElement>(null)
  const gridRef = useRef<HTMLDivElement>(null)
  const upperRef = useRef<HTMLDivElement>(null)
  const lowerRef = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const content = contentRef.current
    const grid = gridRef.current
    const upper = upperRef.current
    const lower = lowerRef.current
    if (!content || !grid || !upper || !lower) return
    const place = () => {
      const available = content.clientHeight
      const upperNatural = upper.getBoundingClientRect().height
      const lowerNatural = lower.getBoundingClientRect().height
      const alone = lowerNatural === 0
      const gap = alone ? 0 : railGap
      const end = alone ? railEnd : 0
      const fits = upperNatural + end + gap + lowerNatural <= available
      // The lower group gets what it needs up to half the window, or all the
      // height the upper group leaves when that is more.
      const lowerHeight = fits
        ? lowerNatural
        : Math.min(lowerNatural, Math.max(available / 2, available - gap - upperNatural))
      const upperHeight = fits ? upperNatural + end : Math.min(upperNatural + end, available - gap - lowerHeight)
      grid.style.setProperty('--rail-upper-height', `${upperHeight}px`)
      grid.style.setProperty('--rail-upper-end', `${end}px`)
      grid.style.setProperty('--rail-lower-height', `${lowerHeight}px`)
      grid.style.setProperty('--rail-lower-top', `${upperHeight + gap}px`)
      // An uncapped group clips nothing, so a tooltip can open past its edge.
      upper.parentElement?.toggleAttribute('data-capped', upperNatural + end - upperHeight > 0.5)
      lower.parentElement?.toggleAttribute('data-capped', lowerNatural - lowerHeight > 0.5)
    }
    place()
    const observer = new ResizeObserver(place)
    for (const element of [content, upper, lower]) observer.observe(element)
    return () => observer.disconnect()
  }, [])
  return { contentRef, gridRef, upperRef, lowerRef }
}

// A wide tooltip must not widen the page, so each group cuts its overflow at the
// sides.
const railGroup =
  'lg:sticky lg:overflow-x-clip lg:col-start-2 lg:row-span-3 lg:row-start-1 lg:-mx-6 lg:-mb-6 lg:min-w-0 lg:self-start lg:data-capped:scroll-py-2 lg:data-capped:overflow-y-auto lg:data-capped:[scrollbar-width:thin]'

// Mount each section once. The plan follows dependencies and precedes context
// at every width.
function FullBody({
  item,
  headingRef,
}: {
  item: ActivityItem
  headingRef: (heading: HTMLHeadingElement | null) => void
}) {
  const { workspace } = useWorkspaceSelection()
  const { view, select } = useTaskActivityView()
  const { contentRef, gridRef, upperRef, lowerRef } = useRailGroups()
  // Disclosures start closed again for another task or workspace.
  const taskKey = `${workspace}:${item.task.id}`
  return (
    <section
      ref={contentRef}
      aria-label="Task content"
      className="min-h-0 flex-1 overflow-y-auto lg:bg-local lg:bg-[linear-gradient(to_left,var(--color-surface)_23rem,var(--color-border)_23rem,var(--color-border)_calc(23rem+1px),transparent_calc(23rem+1px))]"
    >
      {/* The inspector rail is the scroll region's own background, attached
          locally so it spans the whole scroll height: the 20rem inspector, the
          1.5rem page padding, and half the 3rem column gap, then a 1px border. */}
      <div
        ref={gridRef}
        className="grid grid-cols-1 gap-y-5 px-4 pt-5 pb-6 sm:px-6 lg:grid-cols-[minmax(0,1fr)_20rem] lg:grid-rows-[auto_auto_1fr] lg:gap-x-12 lg:gap-y-0 lg:pt-0"
      >
        <div className={cn(readingMeasure, 'space-y-5 lg:col-start-1 lg:row-start-1 lg:pt-6')}>
          <TaskIdentity item={item} variant="full" headingRef={headingRef} />
          <NextActionCard item={item} routeVariant="full" view={view} />
          <TaskAgentPrompt key={taskKey} item={item} />
        </div>
        {/* The upper rail spans the reading rows. The lower rail sticks below
            it. Each scrolls when full. */}
        <div
          data-task-rail="upper"
          className={cn(
            'max-lg:contents lg:top-0 lg:z-10 lg:pb-(--rail-upper-end) lg:data-capped:max-h-(--rail-upper-height)',
            railGroup,
          )}
        >
          <div ref={upperRef} className="max-lg:contents lg:space-y-5 lg:px-6 lg:pt-6">
            <section aria-label="Properties" className="min-w-0">
              <SectionHeading as="h2" className="mb-1 text-xs font-medium text-faint">
                Properties
              </SectionHeading>
              <TaskFacts item={item} variant="full" columns="one" className="mt-0 gap-y-1.5 border-y-0 py-1" />
            </section>
            <TaskDependencies key={`dependencies:${taskKey}`} item={item} variant="full" />
          </div>
        </div>
        <div className={cn(readingMeasure, 'space-y-5 empty:hidden lg:col-start-1 lg:row-start-2 lg:mt-5')}>
          <TaskPlanSection item={item} variant="full" />
          <TaskDecisions taskId={item.task.id} />
        </div>
        <section
          aria-label="Task inspector"
          data-task-rail="lower"
          className={cn(
            'min-w-0 has-[>div:empty]:hidden lg:top-(--rail-lower-top) lg:mt-(--rail-lower-top) lg:data-capped:max-h-(--rail-lower-height)',
            railGroup,
          )}
        >
          <div ref={lowerRef} className="space-y-5 lg:px-6 lg:pt-2 lg:pb-6">
            <TaskContextCard
              key={`context:${taskKey}`}
              taskId={item.task.id}
              taskState={item.task.state}
              context={item.task.context}
              compact
            />
            <DecisionModeSection workspace={workspace} level="task" id={item.task.id} />
            <AttachmentsCard attachments={item.attachments ?? []} />
            {/* While a gate is open the evidence belongs with the decision, and
                the gate card renders it there — not twice on one page. */}
            {!isReviewable(item) && (
              <AttachmentsCard attachments={item.verification_evidence ?? []} title="Verification evidence" />
            )}
          </div>
        </section>
        {/* The static relationship graph is gone: relationships are read in
            the explorer panel, and one page does not carry two renderings of
            the same lineage. */}
        <section
          aria-label="Activity"
          className={cn(readingMeasure, 'space-y-4 lg:col-start-1 lg:row-start-3 lg:mt-5')}
        >
          <TaskActivityTabs item={item} routeVariant="full" view={view} onSelectView={select} />
        </section>
      </div>
    </section>
  )
}
