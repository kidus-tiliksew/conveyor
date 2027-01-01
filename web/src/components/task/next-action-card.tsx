import { ArrowDown } from 'lucide-react'
import { deriveCurrentExecutionState, latestPlanRevisionRequest } from '../../lib/activity'
import type { TaskRouteVariant } from '../../lib/task-route'
import type { ActivityItem, NextAction } from '../../lib/types'
import { cn } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { ChoiceRefusalNotice, isRecoveryStop, useChoiceRefusal } from '../inbox/choice-button'
import { KitChangeImpact } from '../inbox/kit-change'
import { useNextAction } from '../inbox/use-next-actions'
import { Badge } from '../ui/badge'
import { Card, CardContent } from '../ui/card'
import { Skeleton } from '../ui/skeleton'
import { ExecutionFactRows, ExecutionStatusLine, ExecutionTitle } from './execution-summary-details'
import { GateChoices } from './merge-at-gate'
import { CheckStatusList } from './next-action-checks'
import { NextActionParkReason } from './next-action-park-reason'
import { NextActionDeadline } from './next-action-parts'
import { PassiveNextActionBanner } from './passive-next-action-banner'
import { gateAnchorId, isReviewable, useGateSurfaceMounted } from './review-panel'
import type { TaskActivityView } from './task-activity-tabs'
import { claimedWorkOrder, WorkOrderPreemptControl } from './work-order-preempt-card'

// States where nothing is asked of anyone reading the page. On the Timeline
// they take a quiet one-row banner, so the box that asks for nothing never
// outweighs a decision and the timeline starts high on the page.
const passiveKinds = new Set(['working', 'queued'])

// The server's next action, directly under the task's description on the Board
// sheet and the full task route, ahead of its reference data
// (req-operator-next-action AC-7.1; component-web-task-surfaces invariant 32;
// component-next-action invariant 33). It is the one box on task detail that says
// where the task stands: the summary is its only headline, and the current
// order's execution state from deriveCurrentExecutionState adds just the lines
// its `facts` mark as saying more than that summary (DEC-61; AC-1.7). One
// decision has one surface per view: on the Timeline the human gate carries the
// statement and choices beside the evidence, and this card shrinks to one line
// pointing at it. On Flow no gate is mounted, so this card carries them itself,
// except that a `working` or `queued` card prints no deadline (invariant 33).
// No form of the card prints the actor, the question, the if-ignored sentence,
// or the statement's identifiers; the CLI and MCP reads keep them
// (req-operator-next-action AC-1.9; component-next-action invariant 41).
export function NextActionCard({
  item,
  routeVariant,
  view,
}: {
  item: ActivityItem
  routeVariant: TaskRouteVariant
  view: TaskActivityView
}) {
  const gateOpen = view === 'timeline' && isReviewable(item)
  const gateSurface = useGateSurfaceMounted(item)
  const { data: action, isLoading } = useNextAction(item.task.id)
  const canRecover = useWorkspaceCapability('recover_work')
  const { workspace } = useWorkspaceSelection()
  // A refused or failed recovery choice of this task. The card prints it in
  // every branch below, so the reason stays readable after the refetch turns
  // the card into a banner, a gate link, or a finished task
  // (req-operator-next-action AC-1.4; component-web-task-surfaces invariant 46).
  const refusal = useChoiceRefusal(workspace, item.task.id)
  const refusalNotice = refusal && <ChoiceRefusalNotice refusal={refusal} />
  // A claimed order keeps its stop affordance whether or not an execution
  // state maps (a claimed refresh-review round does not), and it renders once.
  const preemptOrder = canRecover ? claimedWorkOrder(item) : undefined
  if (isLoading) return <Skeleton className={gateOpen && gateSurface ? 'h-11' : 'h-20'} />
  // A finished task has no card. A task that only waits on other tasks has no
  // card either, in both views: its status badge and its dependency list state
  // the wait, so its summary prints nowhere on task detail. A claimed order's
  // stop control and a refused choice still render
  // (req-operator-next-action AC-7.1; component-next-action invariant 33; DEC-192).
  if (!action || action.kind === 'terminal' || action.kind === 'blocked') {
    if (refusalNotice)
      return (
        <section aria-label="Next action" className="min-w-0 space-y-2">
          {preemptOrder && <WorkOrderPreemptControl order={preemptOrder} />}
          {refusalNotice}
        </section>
      )
    return preemptOrder ? <WorkOrderPreemptControl order={preemptOrder} /> : null
  }
  const execution = deriveCurrentExecutionState(item, action)
  const operator = action.actor === 'operator'
  const paused = execution?.status === 'paused'
  const actionBadge = (
    <Badge variant={operator ? 'attention' : action.kind === 'merging' ? 'positive' : 'default'}>{action.label}</Badge>
  )
  if (gateOpen && gateSurface) {
    const planRevision = item.next_action?.kind === 'plan_revision' && latestPlanRevisionRequest(item.summaries)
    return (
      <section aria-label="Next action" className="min-w-0 space-y-2">
        <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 rounded-lg border border-attention/40 bg-card px-3 py-2">
          {actionBadge}
          <h2
            className="min-w-0 text-sm font-medium max-sm:order-last max-sm:basis-full sm:flex-[1_1_14rem] sm:truncate"
            title={action.summary}
          >
            {action.summary}
          </h2>
          <button
            type="button"
            data-go-to-gate
            onClick={() => document.getElementById(gateAnchorId(item.task.id))?.scrollIntoView({ block: 'end' })}
            className="inline-flex shrink-0 items-center gap-1 rounded text-xs font-medium text-primary hover:underline focus-visible:outline-2 focus-visible:outline-primary max-sm:ml-auto pointer-coarse:-my-1.5 pointer-coarse:min-h-10"
          >
            Go to decision
            <ArrowDown aria-hidden="true" className="size-3.5" />
          </button>
        </div>
        {preemptOrder && <WorkOrderPreemptControl order={preemptOrder} />}
        {/* The gate below prints a refused decision on changed checks beside
            its choices. The plan revision card prints no refusal. */}
        {(!refusal?.kitChange || planRevision) && refusalNotice}
      </section>
    )
  }
  if (view === 'timeline' && passiveKinds.has(action.kind) && action.choices.length === 0 && !paused) {
    // Keyed so a menu panel never carries over to another task, workspace, or order.
    const banner = (
      <PassiveNextActionBanner
        key={`${workspace}:${item.task.id}:${action.current_order?.id ?? ''}`}
        item={item}
        action={action}
        preemptOrder={preemptOrder}
      />
    )
    if (!refusalNotice) return banner
    return (
      <div className="min-w-0 space-y-2" data-refusal-after-banner>
        {banner}
        {refusalNotice}
      </div>
    )
  }
  if (action.kind === 'stalled' && isRecoveryStop(action.details)) {
    return (
      <section aria-label="Next action">
        <Card className="overflow-hidden border-attention/40">
          <CardContent className="space-y-3 py-3">
            <div className="-mx-4 -mt-3 flex flex-wrap items-center gap-2 border-b border-attention/25 bg-attention-soft px-4 py-2">
              {actionBadge}
              <span data-stop-status className="text-xs font-medium text-muted">
                {recoveryStopStatus(action)}
              </span>
            </div>
            <h2
              data-stop-failure
              className="max-h-60 overflow-y-auto whitespace-pre-wrap break-words text-sm leading-6 [overflow-wrap:anywhere]"
            >
              {action.details.last_failure?.trim() || action.summary}
            </h2>
            {!gateOpen && (
              <GateChoices taskId={item.task.id} action={action} routeVariant={routeVariant} refusalShownByParent />
            )}
            {refusalNotice}
          </CardContent>
        </Card>
      </section>
    )
  }
  return (
    <section aria-label="Next action">
      <Card className={cn('overflow-hidden', (paused || (!execution && operator)) && 'border-attention/40')}>
        <CardContent className="space-y-2.5 py-3">
          {/* A state waiting on a person tints only its header line, as the
              timeline's gate does: a whole brown card is more alarm than it carries. */}
          <div
            className={cn(
              'flex flex-wrap items-center gap-2',
              (paused || operator) && '-mx-4 -mt-3 mb-3 border-b border-attention/25 bg-attention-soft px-4 py-2',
            )}
          >
            {actionBadge}
            {/* A paused card names its stage beside the server's badge, once,
                and prints no second paused status (component-next-action
                invariant 33). */}
            {execution && paused && <ExecutionStatusLine state={execution} stageOnly />}
          </div>
          {execution && !paused && <ExecutionStatusLine state={execution} />}
          <h2 className="text-sm font-semibold leading-6">{action.summary}</h2>
          {execution && execution.title !== action.label && <ExecutionTitle state={execution} />}
          {action.kind === 'parked' && <NextActionParkReason item={item} />}
          {action.kind === 'verification_disposition' && <DispositionCheckpointRequest action={action} />}
          <CheckStatusList action={action} />
          <KitChangeImpact taskId={item.task.id} action={action} />
          {execution && <ExecutionFactRows state={execution} routeVariant={routeVariant} />}
          {!gateOpen && (
            <GateChoices taskId={item.task.id} action={action} routeVariant={routeVariant} refusalShownByParent />
          )}
          {refusalNotice}
          {!passiveKinds.has(action.kind) && <NextActionDeadline deadline={action.deadline} />}
          {preemptOrder && (
            <div className="border-t border-border/60 pt-2.5">
              <WorkOrderPreemptControl order={preemptOrder} />
            </div>
          )}
        </CardContent>
      </Card>
    </section>
  )
}

const stopStages: Record<string, string> = {
  spec: 'Plan',
  implement: 'Implement',
  verify: 'Verify',
  review: 'Review',
  risk: 'Risk rating',
}

// The status line of the two recovery stops after the server's label: the
// stage, and the recovery count when automatic recovery is spent. The count
// comes from the server's details, never from the summary.
function recoveryStopStatus(action: NextAction) {
  const stage = stopStages[action.current_order?.stage ?? ''] ?? ''
  const count =
    action.details.stall_reason === 'automatic_recovery_exhausted' ? action.details.recovery_count : undefined
  const recoveries = count === undefined ? '' : `${count} ${count === 1 ? 'recovery' : 'recoveries'}`
  return [stage, recoveries].filter(Boolean).join(' · ')
}

// A verify order released at its sealed verification checkpoint states its
// decision request in details.checkpoint. The card prints the server's text
// as written, above the disposition entries that the choice opens
// (component-next-action invariant 15; DEC-133(1)).
function DispositionCheckpointRequest({ action }: { action: NextAction }) {
  const request = action.details?.checkpoint?.trim()
  if (!request) return null
  return (
    <section
      aria-label="Verification checkpoint request"
      data-checkpoint-request
      className="rounded-lg border border-border px-3 py-2.5"
    >
      <h3 className="text-xs font-medium text-muted">The verify agent asks</h3>
      <p className="mt-1 whitespace-pre-wrap break-words text-sm">{request}</p>
    </section>
  )
}
