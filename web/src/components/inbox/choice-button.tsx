import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, useEffect, useId, useRef, useState, useSyncExternalStore } from 'react'
import { fetchTaskFindings, GateMutationError, postNextActionChoice } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { type MutationWorkspace, taskDetailQueryKey, taskFindingsQueryKey } from '../../lib/query-keys'
import type { TaskRouteVariant } from '../../lib/task-route'
import type { DispositionAnswer, NextActionChoice, NextActionDetails } from '../../lib/types'
import { cn } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { TaskRestartControl } from '../task/task-restart-dialog'
import { useTaskDetail } from '../task/use-task-detail'
import { Button } from '../ui/button'
import { Textarea } from '../ui/input'
import { AdjudicationList, canRetryClearedApproval, selectDisputedFindings } from './adjudication-list'
import { type AdjudicationAnswer, type AdjudicationState, choiceBody } from './choice-bodies'
import { DispositionList } from './disposition-list'
import { Kbd, useShortcutChoice } from './inbox-keyboard'
import { nextActionQueryKey, nextActionsQueryKey } from './use-next-actions'

// The choices whose effects a recovery decision prints under its row.
const effectChoiceIds = new Set(['recover', 'start_over'])

// The refusals the routes behind a recovery decision's choices answer, by
// their text, and the condition each states in plain words. The routes answer
// plain text with no error code, and the text can name a work order or task
// ID. Recover posts to the work-order recover route, Redispatch and a parked
// task's Recover to the task redispatch route, and Close to the task close
// route; Start over opens its own dialog and Change policy is not sent from
// this page (req-operator-next-action AC-1.4, AC-1.9; component-next-action
// invariant 41).
const recoveryRefusals: [RegExp, string][] = [
  // core.WorkOrderRecoverStateRefusal
  [
    /is not released, expired, or retry-suppressed/,
    'Conveyor can recover this work order only after it is released, expires, or has its retries paused.',
  ],
  // workorder.Service.Recover, a pending plan revision
  [
    /awaits the pending plan-revision decision/,
    'Conveyor cannot recover this work order while the task waits for a plan revision decision.',
  ],
  // RecoverWorkOrderCommand, a concurrent change
  [/changed during recovery/, 'The work order changed while Conveyor recovered it.'],
  // workorder.Service.Recover, no request ID
  [/recovery request_id is required/, 'The recovery request was incomplete.'],
  // core.TaskRedispatchActiveRefusal
  [/^task is already active$/, 'This task is already running, so Conveyor cannot put it back in the queue.'],
  // core.TaskRedispatchPlanRevisionRefusal
  [/waiting at the plan-revision decision gate/, 'This task waits for a plan revision decision.'],
  // core.TaskRedispatchPlanRevisionUnreadableRefusal and store.ErrPlanRevisionGateUnreadable
  [
    /unreadable plan-revision request|plan-revision gate is unreadable/,
    'Conveyor cannot read the plan revision request of this task.',
  ],
  // core.TaskHeldByWorkOrderRefusal
  [/stage is held by a work order/, 'A work order holds the stage of this task. Recover that work order instead.'],
  // core.TaskRedispatchNoStageRefusal
  [/has no decided next stage/, 'This task has no next stage to go back to.'],
  // store.ErrTaskTerminal
  [/task is already terminal/, 'This task is already closed or merged.'],
  // store.WorkOrderRecoveryRefusal (internal/store/lifecycle_store.go), the
  // recovery guard both store backends run before the state check
  [/was superseded by same-stage successor/, 'A newer work order took over this stage.'],
  [
    /cannot be recovered after its task reached the merge gate/,
    'The task has reached the merge gate, so this work order cannot be recovered.',
  ],
  [
    /cannot be recovered after its task reached the terminal task state/,
    'The task is approved, merged, or closed, so this work order cannot be recovered.',
  ],
  [/is not a work-order stage/, 'This work order has a stage that Conveyor cannot recover.'],
  [/has passed the plan gate/, 'The task has moved past the plan stage of this work order.'],
  [/^verify work order \S+ is superseded$/, 'The task has moved past the verify stage of this work order.'],
  [/has advanced to review/, 'The task has moved past the stage of this work order, to review.'],
  [/has advanced to verify/, 'The task has moved past the stage of this work order, to verify.'],
  // core.ValidateVerifyDispatch, through the recovery guard
  [/verify stage is off in task/, 'The verify stage is off for this task.'],
  [/next_stage is \S+, not verify/, 'The task is no longer at the verify stage.'],
  [/cannot be claimed: the order has no head/, 'This verify order has no commit to verify.'],
  [/differs from the verify head/, 'This verify order is for a different commit than the one to verify.'],
  // core.ErrInvalidTransition
  [/^invalid \S+ transition from/, 'The current state of this task does not allow this choice.'],
  // store.ErrNotFound
  [/resource not found/, 'Conveyor cannot find this work order or task.'],
]

// What a recovery decision's failed choice says, held for its task in the
// dashboard session rather than in the choice row. A 409 refetch can change the
// next action so that the row unmounts (a passive banner, a terminal task) or
// renders without effects; the reason stays bound to the submitted choice and
// readable wherever the task's next action shows. It clears when the operator
// sends another choice for the task or reloads the page, never on a refetch
// (req-operator-next-action AC-1.4, AC-1.9; component-web-task-surfaces
// invariant 46).
export type ChoiceRefusal = { label: string; refused: boolean; text: string }
const choiceRefusals = new Map<string, ChoiceRefusal>()
const choiceRefusalListeners = new Set<() => void>()
const choiceRefusalKey = (workspace: string, taskId: string) => `${workspace}\u0000${taskId}`

function setChoiceRefusal(workspace: string, taskId: string, refusal: ChoiceRefusal | undefined) {
  const key = choiceRefusalKey(workspace, taskId)
  if (refusal) choiceRefusals.set(key, refusal)
  else if (!choiceRefusals.delete(key)) return
  for (const listener of choiceRefusalListeners) listener()
}

function subscribeChoiceRefusals(listener: () => void) {
  choiceRefusalListeners.add(listener)
  return () => {
    choiceRefusalListeners.delete(listener)
  }
}

export function useChoiceRefusal(workspace: string, taskId: string) {
  return useSyncExternalStore(subscribeChoiceRefusals, () => choiceRefusals.get(choiceRefusalKey(workspace, taskId)))
}

// The lifecycle commands a recovery decision's choices can apply, and each
// source state from which internal/core/lifecycle.go refuses the command, in
// plain words. Redispatch applies task.recover, or intervention.redirect,
// refresh.review, or intake.finalize by the state its handler read
// (core.TaskRedispatchCommand); Close applies task.cancel; Recover applies
// order.recover. The store's refusal names the state it found, so a race such
// as a parked task that enters the queue before task.recover lands names the
// queue. The command, the allowed transitions, and any ID stay off the card;
// a pair outside this table keeps the generic sentence
// (req-operator-next-action AC-1.4, AC-1.9).
const taskStateSentences: Record<string, string> = {
  claiming: 'This task is still being taken in, so Conveyor cannot do this yet.',
  queued: 'This task is already in the queue.',
  running: 'This task is already running.',
  awaiting_human: 'This task is waiting for a decision from a person.',
  approved: 'This task is approved and waiting to merge.',
  merged: 'This task is already merged.',
  closed: 'This task is already closed.',
  parked: 'This task is parked.',
}
const workOrderStateSentences: Record<string, string> = {
  queued: 'This work order is already in the queue.',
  claimed: 'An agent is already working on this work order.',
  submitted: 'This work order is already submitted for review.',
  completed: 'This work order is already finished.',
  cancelled: 'This work order was cancelled.',
}
const refusedTransitions: Record<string, { sentences: Record<string, string>; states: string[] }> = {
  'task task.recover': {
    sentences: taskStateSentences,
    states: ['claiming', 'queued', 'running', 'awaiting_human', 'approved', 'merged', 'closed'],
  },
  'task task.cancel': { sentences: taskStateSentences, states: ['merged', 'closed'] },
  'task intervention.redirect': {
    sentences: taskStateSentences,
    states: ['claiming', 'queued', 'running', 'approved', 'merged', 'closed', 'parked'],
  },
  'task refresh.review': {
    sentences: taskStateSentences,
    states: ['claiming', 'queued', 'running', 'awaiting_human', 'merged', 'closed', 'parked'],
  },
  'task intake.finalize': {
    sentences: taskStateSentences,
    states: ['queued', 'running', 'awaiting_human', 'approved', 'merged', 'closed', 'parked'],
  },
  'work_order order.recover': {
    sentences: workOrderStateSentences,
    states: ['queued', 'claimed', 'submitted', 'completed', 'cancelled'],
  },
}

// The plain sentence for a refused lifecycle transition that names a known
// command and a source state core refuses it from; undefined for any other
// text.
function refusedTransitionState(text: string): string | undefined {
  const match = /^invalid (task|work_order) transition from "([a-z_]+)" with command "([a-z_.]+)"/.exec(text)
  if (!match) return undefined
  const entry = refusedTransitions[`${match[1]} ${match[3]}`]
  return entry?.states.includes(match[2]) ? entry.sentences[match[2]] : undefined
}

// The plain sentence for a recovery decision's failed choice. A 409 is
// classified from the raw response body first, so a known refusal is named
// even when the shared decoder drops its text (an invalid transition lists its
// allowed transitions with "->"), and then from the decoded message; text that
// matches no row reads as a generic refusal. Any other failure reads by its
// status, and no answer at all reads as a network failure. No server text is
// printed.
function recoveryFailure(error: unknown, label: string): ChoiceRefusal {
  if (error instanceof GateMutationError) {
    if (error.status === 409) {
      const raw = (error.body ?? '').trim()
      const known =
        refusedTransitionState(raw) ??
        refusedTransitionState(error.message) ??
        recoveryRefusals.find(([pattern]) => pattern.test(raw))?.[1] ??
        recoveryRefusals.find(([pattern]) => pattern.test(error.message))?.[1]
      return {
        label,
        refused: true,
        text: known ?? 'Conveyor refused this choice in the current state of the task. The card now shows that state.',
      }
    }
    const text =
      error.status === 400
        ? 'Conveyor did not accept the request that this page sent.'
        : error.status === 401
          ? 'Your sign-in has ended. Sign in again, then look at the task.'
          : error.status === 403
            ? 'You do not have permission to take this choice in this workspace.'
            : error.status === 404
              ? 'Conveyor cannot find this work order or task.'
              : error.status >= 500
                ? 'Conveyor could not record this choice because of a server error.'
                : 'Conveyor could not record this choice.'
    return { label, refused: false, text }
  }
  if (error instanceof TypeError)
    return {
      label,
      refused: false,
      text: 'Conveyor did not answer, so the choice may not have been recorded. Look at the task before you try again.',
    }
  return { label, refused: false, text: errorMessage(error, 'Could not record this choice.') }
}

// A recovery decision's failed choice, under its choice row or, when the row
// is gone, wherever the task's next action shows.
export function ChoiceRefusalNotice({ refusal }: { refusal: ChoiceRefusal }) {
  return (
    <div data-choice-refusal role="status" className="space-y-0.5 text-xs">
      <p className="font-medium text-foreground">
        {refusal.refused ? `Conveyor refused ${refusal.label}.` : `Conveyor did not record ${refusal.label}.`}
      </p>
      <p className="text-xs text-failure">{refusal.text}</p>
    </div>
  )
}

// Every choice button shares one height and one class, so a disabled choice
// never changes the row's alignment; `choiceButtonClass` is exported for the
// merge-at-gate button, which renders in the same row.
export const choiceButtonClass = 'h-auto min-h-8 max-w-full py-1.5 text-left whitespace-normal [overflow-wrap:anywhere]'

// A disabled choice's reason as the reasons block under the row prints it.
export type ChoiceReason = { id: string; label: string; text: string; choice?: string }

// The server's choices for one next action, rendered generically on the inbox,
// the task-detail next-action card and the human gate (AC-1.4, AC-1.7, AC-1.8).
// Every server choice renders (DEC-61): its label, its effect and its endpoint.
// A choice the caller may not take, or whose input this client cannot build,
// renders disabled with its reason. The reasons print as one block under the
// row, one line per disabled choice naming it, and each disabled button points
// at its line through aria-describedby; a reason never sits under its own
// button, where it would change the row's height and alignment.
// Every choice shares one wrapping row with exactly one primary button
// (component-next-action): `primaryId` names it when the caller
// knows the decision's primary, as GateChoices does, and otherwise the first
// choice that renders enabled takes it. `leading` renders first in the row and
// `leadingReason` joins the reasons block for it. `status` renders above the
// row. The `grid` layout, which only the merge-approval gate uses, stacks on a
// phone: `leading` on its own full-width line with the other choices in two
// equal-width columns below it. From `sm` up it is the same one row as every
// other decision (component-web-task-surfaces, Next-action card).
// The `footer` layout is the Inbox detail's one action row: buttons at their
// natural width from md up, filling the line below it.
// `effects` marks a recovery decision (stalled, dispatch exhausted, parked):
// each offered Recover and Start over prints its server effect under the row,
// so the difference between them shows before a click, and each button points
// at its effect through aria-describedby. On such a decision no title carries
// a method or route, and a choice without a printed effect keeps only its
// effect as its title (req-operator-next-action REQ-1, AC-1.9, AC-2.1;
// component-next-action invariants 17, 41).
export function NextActionChoices({
  taskId,
  choices,
  details,
  onActed,
  primaryId,
  cautionId,
  leading,
  leadingReason,
  status,
  layout = 'row',
  routeVariant = 'sheet',
  onRestarted,
  effects = false,
  refusalShownByParent = false,
}: {
  taskId: string
  choices: NextActionChoice[]
  details?: NextActionDetails
  onActed?: (choice: NextActionChoice) => void
  primaryId?: string | null
  // The choice that overrides a warning stated above the row. It keeps its role
  // but wears a caution outline, so it does not contradict that warning.
  cautionId?: string
  leading?: ReactNode
  leadingReason?: ChoiceReason
  status?: ReactNode
  layout?: 'row' | 'grid' | 'footer'
  routeVariant?: TaskRouteVariant
  onRestarted?: () => void
  effects?: boolean
  // The caller prints the recovery refusal itself (NextActionCard does, so
  // the reason outlives this row).
  refusalShownByParent?: boolean
}) {
  const reasonPrefix = useId()
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const [composing, setComposing] = useState<NextActionChoice | null>(null)
  const [input, setInput] = useState('')
  // The operator's answer for each attempt of a disposition set, by run ID.
  const [answers, setAnswers] = useState<Record<string, DispositionAnswer>>({})
  const [adjudicationAnswers, setAdjudicationAnswers] = useState<Record<string, AdjudicationAnswer>>({})
  const [approveIfCleared, setApproveIfCleared] = useState(false)
  const [restarting, setRestarting] = useState(false)
  // A disposition set the server states again with other attempts, or another
  // task, clears every answer, so no answer carries over to an attempt the
  // operator has not seen (component-next-action invariant 15).
  const dispositionKey = `${taskId}\u0000${(details?.dispositions ?? []).map((entry) => `${entry.context_id}/${entry.run_id}/${entry.input_digest}/${(entry.operation_ids ?? []).join(',')}`).join('|')}`
  useEffect(() => {
    void dispositionKey
    setAnswers({})
  }, [dispositionKey])
  useEffect(() => {
    void taskId
    void workspace
    setAdjudicationAnswers({})
    setApproveIfCleared(false)
  }, [taskId, workspace])
  // A choice low on the page opens its input past the fold, confirm included.
  const composerRef = useRef<HTMLDivElement>(null)
  const composingId = composing?.id
  useEffect(() => {
    if (composingId) composerRef.current?.scrollIntoView({ block: 'nearest' })
  }, [composingId])
  // isPending lands a render after the click, so a double click would send
  // twice; the ref closes that window.
  const inFlight = useRef(false)
  // The Inbox binds `c` to one choice of the selected decision (AC-2.11);
  // elsewhere this is null and no choice carries a key.
  const shortcut = useShortcutChoice()
  const refusal = useChoiceRefusal(workspace, taskId)

  const mutation = useMutation({
    onMutate: (): MutationWorkspace => ({ workspace }),
    mutationFn: async ({
      choice,
      text,
      chosen,
      adjudication,
    }: {
      choice: NextActionChoice
      text: string
      chosen: Record<string, DispositionAnswer>
      adjudication?: AdjudicationState
      // Whether the choice was sent from a recovery decision, fixed when it
      // was sent so the refreshed card's kind never changes how it reads.
      recovery: boolean
    }) => {
      const contract = choiceBody(choice.id)
      if (!contract) throw new Error('This choice cannot be sent from this page.')
      const requestId = crypto.randomUUID()
      await postNextActionChoice(
        workspace,
        choice,
        contract.body(text, requestId, details, chosen, adjudication),
        contract.idempotent ? requestId : undefined,
      )
    },
    onError: (error, { choice, recovery }, context) => {
      if (recovery) setChoiceRefusal(context?.workspace ?? workspace, taskId, recoveryFailure(error, choice.label))
    },
    onSuccess: (_result, { choice }) => {
      setComposing(null)
      setInput('')
      setAnswers({})
      setAdjudicationAnswers({})
      setApproveIfCleared(false)
      onActed?.(choice)
    },
    onSettled: async (_result, error, variables, context) => {
      inFlight.current = false
      // A conflict means the task moved under the operator: refetch so the
      // current state renders beside the refusal. Any other failure leaves the
      // state as it was, so nothing is refetched, except adjudicate_findings
      // whose post-write approval step may fail after persisting adjudications.
      const acted = context?.workspace ?? workspace
      if (error != null && !(error instanceof GateMutationError && error.status === 409)) {
        if (variables.choice.id === 'adjudicate_findings') {
          await client.invalidateQueries({ queryKey: taskFindingsQueryKey(acted, taskId) })
        }
        return
      }
      await Promise.all([
        client.invalidateQueries({ queryKey: nextActionsQueryKey(acted) }),
        client.invalidateQueries({ queryKey: nextActionQueryKey(acted, taskId) }),
        client.invalidateQueries({ queryKey: ['activity'] }),
        client.invalidateQueries({ queryKey: ['pending-proposals', acted] }),
        client.invalidateQueries({ queryKey: taskDetailQueryKey(acted, taskId) }),
        client.invalidateQueries({ queryKey: taskFindingsQueryKey(acted, taskId) }),
      ])
    },
  })

  const contract = composing ? choiceBody(composing.id) : undefined
  const adjudicating = contract?.composer === 'adjudications'
  const findingsQuery = useQuery({
    queryKey: taskFindingsQueryKey(workspace, taskId),
    queryFn: ({ signal }) => fetchTaskFindings(workspace, taskId, signal),
    enabled: adjudicating,
  })
  const disputedFindings = selectDisputedFindings(findingsQuery.data ?? [])
  const retryClearedApproval = disputedFindings.length === 0 && canRetryClearedApproval(findingsQuery.data ?? [])

  const send = (choice: NextActionChoice, text: string) => {
    if (inFlight.current) return
    inFlight.current = true
    // A new act on the task replaces the reason of its last refused one.
    setChoiceRefusal(workspace, taskId, undefined)
    mutation.mutate({
      choice,
      text,
      chosen: answers,
      adjudication:
        choiceBody(choice.id)?.composer === 'adjudications'
          ? { findings: disputedFindings, answers: adjudicationAnswers, approveIfCleared, retryClearedApproval }
          : undefined,
      recovery: effects,
    })
  }

  if (choices.length === 0 && !leading && !status) return null
  const dispositionEntries = contract?.composer === 'dispositions' ? (details?.dispositions ?? []) : []
  const unansweredDispositions =
    contract?.composer === 'dispositions' &&
    (dispositionEntries.length === 0 || dispositionEntries.some((entry) => !answers[entry.run_id]))
  const unansweredAdjudications =
    adjudicating &&
    (findingsQuery.isPending ||
      findingsQuery.error != null ||
      (!retryClearedApproval &&
        (disputedFindings.length === 0 ||
          disputedFindings.some(
            (entry) =>
              !adjudicationAnswers[entry.finding_id]?.resolution ||
              !adjudicationAnswers[entry.finding_id]?.rationale.trim(),
          ))))
  const unanswered = unansweredDispositions || unansweredAdjudications
  const reasons = choices.map((choice) => {
    const body = choiceBody(choice.id)
    return !choice.allowed
      ? `Needs the ${choice.capability.replaceAll('_', ' ')} capability.`
      : !body
        ? 'This page cannot send this choice.'
        : (body.unavailable?.(details) ?? '')
  })
  const primary = primaryId !== undefined ? primaryId : (choices.find((_, index) => reasons[index] === '')?.id ?? null)
  const grid = layout === 'grid'
  const footer = layout === 'footer'
  const reasonId = (index: number) => `${reasonPrefix}-reason-${index}`
  const effectId = (index: number) => `${reasonPrefix}-effect-${index}`
  const printsEffect = (choice: NextActionChoice) => effects && effectChoiceIds.has(choice.id) && choice.effect !== ''
  const effectLines = choices.flatMap((choice, index) =>
    printsEffect(choice) ? [{ id: effectId(index), choice }] : [],
  )
  const reasonLines: ChoiceReason[] = [
    ...(leadingReason ? [leadingReason] : []),
    ...choices.flatMap((choice, index) =>
      reasons[index] ? [{ id: reasonId(index), label: choice.label, text: reasons[index], choice: choice.id }] : [],
    ),
  ]
  return (
    <div data-next-action-choices className="min-w-0 space-y-2">
      {status}
      <div
        data-choice-row={layout}
        className={
          grid
            ? 'grid w-full min-w-0 grid-cols-2 items-stretch gap-2 sm:flex sm:flex-wrap'
            : 'flex min-w-0 flex-wrap items-stretch gap-2'
        }
      >
        {leading && (grid ? <div className="col-span-2 flex min-w-0 sm:contents">{leading}</div> : leading)}
        {choices.map((choice, index) => {
          const body = choiceBody(choice.id)
          const reason = reasons[index]
          const keyed = shortcut === choice.id && reason === ''
          return (
            // A long server label (a task-context choice names its target)
            // wraps inside the button rather than overflowing a phone-width
            // card; the label and endpoint stay whole. The wrapper stretches
            // to the line's height, so every button on a line is equally tall.
            <span
              key={choice.id}
              className={`inline-flex max-w-full min-w-0 items-stretch gap-1.5${grid ? ' w-full sm:w-auto' : ''}${footer ? ' max-md:flex-1 max-md:basis-[calc(50%-0.25rem)]' : ''}`}
            >
              <Button
                size="sm"
                className={cn(
                  grid
                    ? `${choiceButtonClass} flex-1 justify-center`
                    : footer
                      ? `${choiceButtonClass} max-md:flex-1 max-md:justify-center`
                      : choiceButtonClass,
                  choice.id === cautionId &&
                    'border-attention/50 text-attention hover:border-attention hover:bg-attention-soft',
                )}
                variant={
                  choice.id === 'reject'
                    ? 'ghost'
                    : choice.id === cautionId
                      ? 'outline'
                      : choice.id === 'close'
                        ? 'destructive'
                        : choice.id === primary && reason === ''
                          ? 'default'
                          : 'secondary'
                }
                title={
                  effects
                    ? printsEffect(choice)
                      ? undefined
                      : choice.effect || undefined
                    : `${choice.effect} (${choice.method} ${choice.path})`
                }
                data-choice={choice.id}
                data-shortcut={keyed ? 'c' : undefined}
                data-endpoint={`${choice.method} ${choice.path}`}
                aria-expanded={body?.input || body?.composer ? composing?.id === choice.id : undefined}
                aria-describedby={
                  [printsEffect(choice) ? effectId(index) : '', reason ? reasonId(index) : '']
                    .filter(Boolean)
                    .join(' ') || undefined
                }
                disabled={mutation.isPending || reason !== ''}
                onClick={() => {
                  mutation.reset()
                  if (body?.dialog === 'restart') {
                    setComposing(null)
                    setRestarting(true)
                    return
                  }
                  if (body?.input || body?.composer) {
                    setComposing((current) => (current?.id === choice.id ? null : choice))
                    setInput('')
                    setAnswers({})
                    setAdjudicationAnswers({})
                    setApproveIfCleared(false)
                    return
                  }
                  send(choice, '')
                }}
              >
                {mutation.isPending && mutation.variables?.choice.id === choice.id ? 'Recording…' : choice.label}
              </Button>
              {keyed && <Kbd className="self-center">c</Kbd>}
            </span>
          )
        })}
      </div>
      {effectLines.length > 0 && (
        // Stacked on a phone; side by side in choice order from `sm` up.
        <div data-choice-effects className="flex flex-col gap-1.5 text-xs leading-5 sm:flex-row sm:gap-4">
          {effectLines.map(({ id, choice }) => (
            <p key={id} id={id} data-choice-effect={choice.id} className="min-w-0 text-muted sm:flex-1">
              <span className="font-medium text-foreground">{choice.label}:</span> {choice.effect}
            </p>
          ))}
        </div>
      )}
      {reasonLines.length > 0 && (
        <ul data-choice-reasons className="space-y-0.5 text-xs text-muted">
          {reasonLines.map((line) => (
            <li key={line.id} id={line.id} data-choice-reason={line.choice}>
              {line.label}: {line.text}
            </li>
          ))}
        </ul>
      )}
      {composing && (contract?.input || contract?.composer) && (
        <div ref={composerRef} className="space-y-2">
          <p className="text-xs text-muted">{composing.effect}</p>
          {contract.composer === 'dispositions' && (
            <DispositionList
              entries={dispositionEntries}
              answers={answers}
              disabled={mutation.isPending}
              onAnswer={(runId, answer) => setAnswers((current) => ({ ...current, [runId]: answer }))}
            />
          )}
          {contract.composer === 'adjudications' && (
            <AdjudicationList
              entries={disputedFindings}
              answers={adjudicationAnswers}
              approveIfCleared={approveIfCleared}
              retryClearedApproval={retryClearedApproval}
              disputeDetails={details?.finding_dispute}
              loading={findingsQuery.isPending}
              error={findingsQuery.error}
              disabled={mutation.isPending}
              onRetry={() => void findingsQuery.refetch()}
              onAnswer={(findingId, answer) =>
                setAdjudicationAnswers((current) => ({ ...current, [findingId]: answer }))
              }
              onApproveIfClearedChange={setApproveIfCleared}
            />
          )}
          {contract.input && (
            <Textarea
              autoFocus
              aria-label={contract.input.label}
              placeholder={contract.input.label}
              className="min-h-16 text-sm"
              value={input}
              onChange={(event) => setInput(event.target.value)}
            />
          )}
          <div className="flex justify-end gap-2">
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                setComposing(null)
                setAnswers({})
                setAdjudicationAnswers({})
                setApproveIfCleared(false)
              }}
            >
              Cancel
            </Button>
            <Button
              size="sm"
              variant={composing.id === 'reject' || composing.id === 'close' ? 'danger' : 'default'}
              disabled={mutation.isPending || (Boolean(contract.input?.required) && !input.trim()) || unanswered}
              onClick={() => send(composing, input)}
            >
              {composing.label.replace(/…$/, '')}
            </Button>
          </div>
        </div>
      )}
      {/* A recovery decision's failure reads from the session-held reason,
          classified when the answer arrived (recoveryFailure); every other
          decision keeps the decoded message. The card still refetches on a
          409 and never retries the choice (req-operator-next-action AC-1.4,
          AC-1.9; component-next-action invariant 41; component-web-task-surfaces
          invariant 46). */}
      {mutation.error != null && !mutation.variables?.recovery && (
        <p className="text-xs text-failure">{errorMessage(mutation.error, 'Could not record this choice.')}</p>
      )}
      {refusal && !refusalShownByParent && <ChoiceRefusalNotice refusal={refusal} />}
      {restarting && (
        <RestartChoice
          taskId={taskId}
          routeVariant={routeVariant}
          onClose={() => setRestarting(false)}
          onRestarted={
            onRestarted &&
            (async () => {
              const acted = workspace
              await Promise.all([
                client.invalidateQueries({ queryKey: nextActionsQueryKey(acted) }),
                client.invalidateQueries({ queryKey: nextActionQueryKey(acted, taskId) }),
              ])
              onRestarted()
            })
          }
        />
      )}
    </div>
  )
}

// A `start_over` choice opens the task's restart dialog over the task detail
// read, so the act keeps the dialog's preview, validation and request ID
// (component-web-task-surfaces, Task header). Without `onRestarted` a success
// opens the successor task, as the task header does.
function RestartChoice({
  taskId,
  routeVariant,
  onClose,
  onRestarted,
}: {
  taskId: string
  routeVariant: TaskRouteVariant
  onClose: () => void
  onRestarted?: () => void
}) {
  const { data: item, error, refetch, isFetching } = useTaskDetail(taskId)
  if (item) {
    return (
      <TaskRestartControl
        item={item}
        variant={routeVariant}
        onClose={onClose}
        onRestarted={onRestarted && (() => onRestarted())}
      />
    )
  }
  if (error != null) {
    // Start over is offered only on a recovery decision, so the failed read
    // states the outcome in plain words and never the read's error text,
    // which can name a route (component-next-action invariant 41).
    return (
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <span className="text-failure">Could not load this task.</span>
        <Button size="sm" variant="secondary" disabled={isFetching} onClick={() => void refetch()}>
          Retry
        </Button>
        <Button size="sm" variant="ghost" onClick={onClose}>
          Cancel
        </Button>
      </div>
    )
  }
  return (
    <p role="status" className="text-xs text-muted">
      Loading the task…
    </p>
  )
}
