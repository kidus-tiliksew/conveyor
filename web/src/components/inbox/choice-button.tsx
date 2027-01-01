import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, useEffect, useId, useLayoutEffect, useRef, useState, useSyncExternalStore } from 'react'
import { createPortal } from 'react-dom'
import { fetchTaskFindings, GateMutationError, postNextActionChoice } from '../../lib/api'
import { errorMessage, errorSentence } from '../../lib/errors'
import {
  kitChangesQueryKey,
  type MutationWorkspace,
  taskDetailQueryKey,
  taskFindingsQueryKey,
} from '../../lib/query-keys'
import type { TaskRouteVariant } from '../../lib/task-route'
import type { DispositionAnswer, NextActionChoice, NextActionDetails } from '../../lib/types'
import { cn } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { TaskRestartControl } from '../task/task-restart-dialog'
import { useTaskDetail } from '../task/use-task-detail'
import { Button } from '../ui/button'
import { Input, Textarea } from '../ui/input'
import { AdjudicationList, canRetryClearedApproval, selectDisputedFindings } from './adjudication-list'
import { type AdjudicationAnswer, type AdjudicationState, choiceBody } from './choice-bodies'
import { DispositionList } from './disposition-list'
import { Kbd, useShortcutChoice } from './inbox-keyboard'
import { nextActionQueryKey, nextActionQueryOptions, nextActionsQueryKey } from './use-next-actions'

const kitChangeChoiceIds = new Set(['approve_kit_change', 'reject_kit_change'])

// The choices whose effects print under their row before a click.
const effectChoiceIds = new Set(['recover', 'start_over', ...kitChangeChoiceIds])

// The two stops whose choices use the short layout: a spent automatic
// recovery and a repeated failure. The server's stall reason alone selects
// them. Each effect is its button's tooltip and description, and an open form
// takes the place of the button row.
const recoveryStops = new Set(['identical_failure', 'automatic_recovery_exhausted'])

export function isRecoveryStop(details?: NextActionDetails) {
  return recoveryStops.has(details?.stall_reason ?? '')
}

// What each form of those stops says besides its fields.
const stopForms: Record<string, { note?: string; confirm: string }> = {
  wait_for_task: { note: 'Work resumes when that task merges.', confirm: 'Wait' },
  close: { confirm: 'Close task' },
}

// The refusal codes of the routes behind a recovery decision's choices whose
// message this card prints as the server sends it. Recover posts to the
// work-order recover route, Redispatch and a parked task's Recover to the
// task redispatch route, and Close to the task close route; Start over opens
// its own dialog and Change policy is not sent from this page. The card reads
// the code alone and parses no message text, so a changed message still shows
// and a refusal with an unknown code reads as the generic refusal
// (req-operator-next-action AC-1.4, AC-1.9; req-refusal-next-step AC-1.3;
// component-web-dashboard invariant 13; component-next-action invariant 41).
// A cause that the claim refusals also name keeps their code, with one
// spelling.
export const recoveryRefusalCodes: ReadonlySet<string> = new Set([
  'order_not_recoverable',
  'plan_revision_pending',
  'order_recovery_changed',
  'order_recovery_request_id_missing',
  'task_already_active',
  'plan_revision_unreadable',
  'task_stage_held',
  'task_no_next_stage',
  'task_terminal',
  'order_superseded',
  'merge_gate_reached',
  'invalid_order_stage',
  'plan_gate_passed',
  'verify_superseded',
  'implementation_passed_review',
  'implementation_passed_verify',
  'verify_disabled',
  'verify_not_next',
  'verify_head_missing',
  'verify_head_changed',
  'invalid_transition',
  'recovery_wait_stage',
  'recovery_wait_self',
  'recovery_wait_task_closed',
  'recovery_wait_target_closed',
  'recovery_wait_cycle',
  'recovery_wait_request_conflict',
  'recovery_wait_verification',
])

const unknownRefusal = 'Conveyor refused this choice in the current state of the task.'
const unknownRefusalShown = `${unknownRefusal} The card now shows that state.`

// What a recovery decision's failed choice says, held for its task in the
// dashboard session rather than in the choice row. A 409 refetch can change the
// next action so that the row unmounts (a passive banner, a terminal task) or
// renders without effects; the reason stays bound to the submitted choice and
// readable wherever the task's next action shows. It clears when the operator
// sends another choice for the task or reloads the page, never on a refetch
// (req-operator-next-action AC-1.4, AC-1.9; component-web-task-surfaces
// invariant 46).
// A failed decision on changed checks is held the same way and says so, because
// a stale one always replaces the change that the card shows.
export type ChoiceRefusal = { label: string; refused: boolean; text: string; kitChange?: boolean }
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

// The plain sentence for a recovery decision's failed choice. A 409 with a
// known refusal code shows the server's own message as text; any other 409
// reads as a generic refusal. Any other failure reads by its status, and no
// answer at all reads as a network failure. No body is scanned and no message
// is matched.
function recoveryFailure(error: unknown, label: string): ChoiceRefusal {
  if (error instanceof GateMutationError) {
    if (error.status === 409) {
      const known = error.code !== undefined && recoveryRefusalCodes.has(error.code) ? error.message : undefined
      return {
        label,
        refused: true,
        text: known ?? unknownRefusalShown,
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

// A failed decision on changed checks: the server's own words with what stayed
// as it was and the next step.
function kitChangeFailure(error: unknown, choiceLabel: string): ChoiceRefusal {
  const label = choiceLabel.replace(/…$/, '')
  if (error instanceof GateMutationError)
    return {
      label,
      refused: error.status < 500,
      text: [errorSentence(error), error.remedy].filter(Boolean).join(' '),
      kitChange: true,
    }
  return { ...recoveryFailure(error, label), kitChange: true }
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
  blocked = '',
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
  // Why no choice can be sent now, or '' when nothing holds them.
  blocked?: string
}) {
  const reasonPrefix = useId()
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const [composing, setComposing] = useState<NextActionChoice | null>(null)
  const [input, setInput] = useState('')
  const [secondInput, setSecondInput] = useState('')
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
  // On a recovery stop an open form belongs to one workspace, task, order and
  // choice. On changed checks it belongs to one exact change. A refresh keeps its drafts while the server still offers that
  // choice to this person, and drops them otherwise, so a form never sends an
  // act that the card no longer offers.
  const stop = isRecoveryStop(details)
  const kitChange = choices.some((choice) => kitChangeChoiceIds.has(choice.id))
  const bound = stop || kitChange
  const change = details?.kit_change
  const formScope = stop
    ? [workspace, taskId, details?.stall_reason, details?.order_ids?.join()].join('\u0000')
    : kitChange
      ? [workspace, taskId, change?.base_sha, change?.head_sha, change?.change_digest].join('\u0000')
      : ''
  const offered = composing && choices.find((choice) => choice.id === composing.id && choice.path === composing.path)
  const formHeld = !bound || !composing || offered?.allowed === true
  const openedScope = useRef(formScope)
  useLayoutEffect(() => {
    if (openedScope.current === formScope && formHeld) return
    openedScope.current = formScope
    setComposing(null)
    setInput('')
    setSecondInput('')
  }, [formScope, formHeld])
  // Cancel gives the focus back to the button that opened the form.
  const rowRef = useRef<HTMLDivElement>(null)
  const returnFocus = useRef<string | null>(null)
  useEffect(() => {
    if (composingId || !returnFocus.current) return
    rowRef.current?.querySelector<HTMLElement>(`[data-choice="${returnFocus.current}"]`)?.focus()
    returnFocus.current = null
  }, [composingId])
  // After an act on a recovery stop or on changed checks, a failed re-read leaves the card behind
  // the server. It then sends nothing until a later read succeeds.
  const { dataUpdatedAt } = useQuery({ ...nextActionQueryOptions(workspace, taskId), enabled: false })
  const [failedRefresh, setFailedRefresh] = useState<{ scope: string; readAt: number } | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const readScope = `${workspace}\u0000${taskId}`
  const refreshFailed = bound && failedRefresh?.scope === readScope && failedRefresh.readAt === dataUpdatedAt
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
      second,
      chosen,
      adjudication,
      stated,
    }: {
      choice: NextActionChoice
      text: string
      second: string
      chosen: Record<string, DispositionAnswer>
      adjudication?: AdjudicationState
      // Whether the choice was sent from a recovery decision, fixed when it
      // was sent so the refreshed card's kind never changes how it reads.
      recovery: boolean
      kitChange: boolean
      bound: boolean
      // The details on the card at the click, so a refresh never changes what
      // the decision covers.
      stated?: NextActionDetails
    }) => {
      const contract = choiceBody(choice.id)
      if (!contract) throw new Error('This choice cannot be sent from this page.')
      const requestId = crypto.randomUUID()
      await postNextActionChoice(
        workspace,
        choice,
        contract.body(text, requestId, stated, chosen, adjudication, second),
        contract.idempotent ? requestId : undefined,
      )
    },
    onError: (error, { choice, recovery, kitChange: decidedChange }, context) => {
      if (decidedChange)
        setChoiceRefusal(context?.workspace ?? workspace, taskId, kitChangeFailure(error, choice.label))
      else if (recovery) setChoiceRefusal(context?.workspace ?? workspace, taskId, recoveryFailure(error, choice.label))
    },
    onSuccess: (_result, { choice }) => {
      setComposing(null)
      setInput('')
      setSecondInput('')
      setAnswers({})
      setAdjudicationAnswers({})
      setApproveIfCleared(false)
      onActed?.(choice)
    },
    onSettled: async (_result, error, variables, context) => {
      try {
        // A conflict means the task moved under the operator: refetch so the
        // current state renders beside the refusal. Any other failure leaves the
        // state as it was, so nothing is refetched, except adjudicate_findings
        // whose post-write approval step may fail after persisting adjudications.
        const acted = context?.workspace ?? workspace
        // A decision on changed checks reads again after every failure,
        // because a lost answer can still have recorded it.
        if (error != null && !variables.kitChange && !(error instanceof GateMutationError && error.status === 409)) {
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
          client.invalidateQueries({ queryKey: kitChangesQueryKey(acted, taskId) }),
        ])
        const read = client.getQueryState(nextActionQueryKey(acted, taskId))
        if (!variables.bound || read?.status !== 'error') return
        setFailedRefresh({ scope: `${acted}\u0000${taskId}`, readAt: read.dataUpdatedAt })
        // The card shows no newer state, so the refusal does not say so.
        const prior = choiceRefusals.get(choiceRefusalKey(acted, taskId))
        if (prior?.text === unknownRefusalShown) setChoiceRefusal(acted, taskId, { ...prior, text: unknownRefusal })
      } finally {
        inFlight.current = false
      }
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
    if (inFlight.current || refreshFailed || blocked !== '') return
    if (bound && !choices.some((item) => item === choice && item.allowed)) return
    inFlight.current = true
    // A new act on the task replaces the reason of its last refused one.
    setChoiceRefusal(workspace, taskId, undefined)
    mutation.mutate({
      choice,
      text,
      second: secondInput,
      chosen: answers,
      adjudication:
        choiceBody(choice.id)?.composer === 'adjudications'
          ? { findings: disputedFindings, answers: adjudicationAnswers, approveIfCleared, retryClearedApproval }
          : undefined,
      recovery: (effects || stop) && !kitChange,
      kitChange,
      bound,
      stated: details,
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
  const stopFormReady = input.trim() !== '' && (!contract?.secondInput || secondInput.trim() !== '')
  const reasons = choices.map((choice) => {
    const body = choiceBody(choice.id)
    return !choice.allowed
      ? `Needs the ${choice.capability.replaceAll('_', ' ')} capability.`
      : !body
        ? 'This page cannot send this choice.'
        : (body.unavailable?.(details) ?? blocked)
  })
  const inputLimit = contract?.input?.maxLength
  const inputOver = inputLimit === undefined ? 0 : Math.max(0, [...input.trim()].length - inputLimit)
  const primary = primaryId !== undefined ? primaryId : (choices.find((_, index) => reasons[index] === '')?.id ?? null)
  const grid = layout === 'grid'
  const footer = layout === 'footer'
  const reasonId = (index: number) => `${reasonPrefix}-reason-${index}`
  const effectId = (index: number) => `${reasonPrefix}-effect-${index}`
  const printsEffect = (choice: NextActionChoice) =>
    effects && !stop && effectChoiceIds.has(choice.id) && choice.effect !== ''
  const effectLines = choices.flatMap((choice, index) =>
    printsEffect(choice) ? [{ id: effectId(index), choice }] : [],
  )
  const reasonLines: ChoiceReason[] = [
    ...(leadingReason ? [leadingReason] : []),
    ...choices.flatMap((choice, index) =>
      reasons[index] ? [{ id: reasonId(index), label: choice.label, text: reasons[index], choice: choice.id }] : [],
    ),
  ]
  const stopForm = stop && offered && contract?.input ? stopForms[offered.id] : undefined
  const openStopForm = stopForm && offered && (
    <form
      data-choice-form={offered.id}
      className="space-y-3"
      onSubmit={(event) => {
        event.preventDefault()
        if (!stopFormReady || mutation.isPending) return
        send(offered, input)
      }}
    >
      {contract?.secondInput && (
        <StopField
          label={contract.secondInput.label}
          value={secondInput}
          disabled={mutation.isPending}
          autoFocus
          onChange={setSecondInput}
        />
      )}
      <StopField
        label={contract?.input?.label ?? ''}
        value={input}
        disabled={mutation.isPending}
        autoFocus={!contract?.secondInput}
        onChange={setInput}
      />
      {stopForm.note && <p className="text-xs text-muted">{stopForm.note}</p>}
      <div className="flex justify-end gap-2">
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={mutation.isPending}
          onClick={() => {
            returnFocus.current = offered.id
            setComposing(null)
            setInput('')
            setSecondInput('')
          }}
        >
          Cancel
        </Button>
        <Button
          type="submit"
          size="sm"
          variant={offered.id === 'close' ? 'danger' : 'default'}
          disabled={mutation.isPending || refreshFailed || !stopFormReady}
        >
          {mutation.isPending ? 'Recording…' : stopForm.confirm}
        </Button>
      </div>
    </form>
  )
  const row = (
    <>
      <div
        ref={rowRef}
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
            <ChoiceSlot
              key={choice.id}
              tooltip={stop ? choice.effect : ''}
              tooltipId={effectId(index)}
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
                        ? stop
                          ? 'ghost'
                          : 'destructive'
                        : choice.id === (stop ? 'recover' : primary) && reason === ''
                          ? 'default'
                          : 'secondary'
                }
                title={
                  effects || stop
                    ? stop || printsEffect(choice)
                      ? undefined
                      : choice.effect || undefined
                    : `${choice.effect} (${choice.method} ${choice.path})`
                }
                data-choice={choice.id}
                data-shortcut={keyed ? 'c' : undefined}
                data-endpoint={`${choice.method} ${choice.path}`}
                aria-expanded={body?.input || body?.composer ? composing?.id === choice.id : undefined}
                aria-describedby={
                  [
                    (stop && choice.effect !== '') || printsEffect(choice) ? effectId(index) : '',
                    reason ? reasonId(index) : '',
                  ]
                    .filter(Boolean)
                    .join(' ') || undefined
                }
                disabled={mutation.isPending || refreshFailed || reason !== ''}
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
                    setSecondInput('')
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
            </ChoiceSlot>
          )
        })}
      </div>
      {effectLines.length > 0 && (
        // Stacked on a phone; side by side in choice order from `sm` up.
        <div data-choice-effects className="flex flex-col gap-1.5 text-xs leading-5 sm:flex-row sm:gap-4">
          {effectLines.map(({ id, choice }) => (
            <p key={id} id={id} data-choice-effect={choice.id} className="min-w-0 text-muted sm:flex-1">
              <span className="font-medium text-foreground">{choice.label.replace(/…$/, '')}:</span> {choice.effect}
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
    </>
  )
  return (
    <div data-next-action-choices className="min-w-0 space-y-2">
      {status}
      {openStopForm || row}
      {refreshFailed && (
        <div data-refresh-failed role="status" className="flex flex-wrap items-center gap-2 text-xs">
          <span className="text-failure">Could not refresh the task. Try again.</span>
          <Button
            size="sm"
            variant="secondary"
            disabled={refreshing}
            onClick={() => {
              setRefreshing(true)
              void client
                .refetchQueries({ queryKey: nextActionQueryKey(workspace, taskId), exact: true })
                .finally(() => setRefreshing(false))
            }}
          >
            Try again
          </Button>
        </div>
      )}
      {!stop && composing && (contract?.input || contract?.composer) && (
        <div ref={composerRef} className="space-y-2">
          {!printsEffect(composing) && <p className="text-xs text-muted">{composing.effect}</p>}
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
          {inputOver > 0 && (
            <p role="alert" className="text-xs text-failure">
              The text is {inputOver} {inputOver === 1 ? 'character' : 'characters'} over the limit of {inputLimit}.
            </p>
          )}
          <div className="flex justify-end gap-2">
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                if (bound) returnFocus.current = composing.id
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
              variant={['reject', 'reject_kit_change', 'close'].includes(composing.id) ? 'danger' : 'default'}
              disabled={
                mutation.isPending ||
                refreshFailed ||
                blocked !== '' ||
                inputOver > 0 ||
                (Boolean(contract.input?.required) && !input.trim()) ||
                unanswered
              }
              onClick={() => send(offered ?? composing, input)}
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
      {mutation.error != null && !mutation.variables?.recovery && !mutation.variables?.kitChange && (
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

// One labelled single-line field of a recovery stop's form.
function StopField({
  label,
  value,
  disabled,
  autoFocus,
  onChange,
}: {
  label: string
  value: string
  disabled: boolean
  autoFocus: boolean
  onChange: (value: string) => void
}) {
  const id = useId()
  return (
    <div className="space-y-1">
      <label htmlFor={id} className="block text-xs font-medium text-foreground">
        {label}
      </label>
      <Input
        id={id}
        autoFocus={autoFocus}
        autoComplete="off"
        disabled={disabled}
        value={value}
        onChange={(event) => onChange(event.target.value)}
      />
    </div>
  )
}

// The place of one choice button in its row. With a tooltip, hover and
// keyboard focus show the effect beside the button in a body portal, so the
// card that clips its corners never cuts it, and the hidden copy is the
// description that assistive technology reads at any time. Escape hides it.
function ChoiceSlot({
  tooltip,
  tooltipId,
  className,
  children,
}: {
  tooltip: string
  tooltipId: string
  className: string
  children: ReactNode
}) {
  const slot = useRef<HTMLSpanElement>(null)
  const bubble = useRef<HTMLSpanElement>(null)
  const [open, setOpen] = useState(false)
  const shown = open && tooltip !== ''
  useLayoutEffect(() => {
    if (!shown) return
    const place = () => {
      const anchor = slot.current?.getBoundingClientRect()
      const element = bubble.current
      if (!anchor || !element) return
      const left = Math.max(8, Math.min(anchor.left, document.documentElement.clientWidth - element.offsetWidth - 8))
      const below = anchor.bottom + 6
      const fits = below + element.offsetHeight <= window.innerHeight - 8
      element.style.left = `${left}px`
      element.style.top = `${fits ? below : Math.max(8, anchor.top - element.offsetHeight - 6)}px`
    }
    const onEscape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return
      event.preventDefault()
      event.stopPropagation()
      setOpen(false)
    }
    place()
    window.addEventListener('resize', place)
    document.addEventListener('scroll', place, true)
    document.addEventListener('keydown', onEscape, true)
    return () => {
      window.removeEventListener('resize', place)
      document.removeEventListener('scroll', place, true)
      document.removeEventListener('keydown', onEscape, true)
    }
  }, [shown])
  if (tooltip === '') return <span className={className}>{children}</span>
  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: This wrapper tracks hover and focus of the native button inside it.
    <span
      ref={slot}
      className={className}
      onPointerEnter={(event) => {
        if (event.pointerType !== 'touch') setOpen(true)
      }}
      onPointerLeave={() => setOpen(false)}
      onFocus={(event) => {
        if (event.target.matches(':focus-visible')) setOpen(true)
      }}
      onBlur={() => setOpen(false)}
    >
      {children}
      <span id={tooltipId} hidden>
        {tooltip}
      </span>
      {shown &&
        createPortal(
          <span
            ref={bubble}
            aria-hidden="true"
            data-choice-tooltip
            className="pointer-events-none fixed z-50 w-max max-w-[min(20rem,calc(100vw-1rem))] rounded-md border border-border bg-background px-3 py-2 text-xs text-foreground shadow-lg"
          >
            {tooltip}
          </span>,
          document.body,
        )}
    </span>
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
