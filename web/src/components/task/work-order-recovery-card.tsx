import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Check, Clock3, Link2, RotateCcw, TriangleAlert, X } from 'lucide-react'
import { type Dispatch, type SetStateAction, useCallback, useEffect, useId, useRef, useState } from 'react'
import type { CurrentExecutionState } from '../../lib/activity'
import { confirmRequirementVersion, confirmSystemDesignVersion, recoverWorkOrder, resolveDecision } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { decisionsQueryKey, type MutationWorkspace, taskDetailQueryKey } from '../../lib/query-keys'
import type {
  ActivityItem,
  WorkOrderCheckpointCitation,
  WorkOrderCheckpointDecisionCitation,
  WorkOrderCheckpointDecisionProposal,
  WorkOrderCheckpointDocumentCitation,
  WorkOrderCheckpointPendingProposal,
} from '../../lib/types'
import { cn } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { RequirementEditImpactPreview } from '../documents/requirement-edit-impact'
import { confirmTriggerKey, useVersionConfirm, type VersionConfirmTarget } from '../documents/version-confirm-dialog'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { readableError } from '../ui/error-state'
import { CheckpointProposalDiff } from './checkpoint-proposal-diff'
import { TaskContextAttachmentDialog } from './task-context-attachment-dialog'
import { VerificationCheckpointGrounds } from './verification-checkpoint-grounds'

// Whether the current order needs a recovery act. The current order and
// its state come from the server's next action (deriveCurrentExecutionState);
// a plan revision is decided at the gate, never recovered here.
export function hasOrderRecovery(item: ActivityItem, state: CurrentExecutionState | undefined) {
  return (
    item.next_action?.kind !== 'plan_revision' &&
    state != null &&
    state.kind !== 'running' &&
    state.kind !== 'dependency_waiting' &&
    state.kind !== 'dependency_attention'
  )
}

export function WorkOrderRecoveryCard({
  item,
  state,
}: {
  item: ActivityItem
  state: CurrentExecutionState | undefined
}) {
  if (!state || !hasOrderRecovery(item, state)) return null
  return <RecoveryState item={item} state={state} />
}

function retryCountdown(at: string, now: number) {
  const seconds = Math.max(0, Math.ceil((new Date(at).getTime() - now) / 1000))
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.ceil(seconds / 60)
  if (minutes < 60) return `${minutes}m`
  return `${Math.ceil(minutes / 60)}h`
}

function RecoveryState({ item, state }: { item: ActivityItem; state: CurrentExecutionState }) {
  if (state.kind === 'verification_checkpoint') return <VerificationCheckpointRecovery item={item} state={state} />
  return <WorkOrderRecoveryState item={item} state={state} />
}

// component-web-task-surfaces: the sealed verification checkpoint names its reason, required act,
// submitted head and grounds. Recovery returns the order to verify at that head;
// unresolved operations need the typed disposition, never free-text direction.
function VerificationCheckpointRecovery({ item, state }: { item: ActivityItem; state: CurrentExecutionState }) {
  const { order } = state
  const checkpoint = order.checkpoint?.verification
  const canOperateGates = useWorkspaceCapability('operate_gates')
  const canRecoverWork = useWorkspaceCapability('recover_work')
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const requestId = useRef(crypto.randomUUID())
  const mutation = useMutation({
    mutationFn: () => recoverWorkOrder(workspace, order.id, requestId.current),
    onMutate: (): MutationWorkspace => ({ workspace }),
    onSuccess: (_data, _variables, started) => {
      if (started) void queryClient.invalidateQueries({ queryKey: taskDetailQueryKey(started.workspace, item.task.id) })
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
    },
  })
  if (!checkpoint) return null
  const operations = checkpoint.operation_ids ?? []
  return (
    <section
      aria-label="Verification checkpoint"
      className="space-y-3 rounded-lg border border-border bg-card px-3 py-3"
    >
      <div className="flex items-start gap-2">
        <TriangleAlert className="mt-0.5 size-4 shrink-0 text-attention" aria-hidden />
        <div className="min-w-0 space-y-1 leading-5">
          <p className="text-xs font-medium text-attention">{state.title}</p>
          <p className="whitespace-pre-wrap break-words text-sm text-foreground">{checkpoint.reason}</p>
        </div>
      </div>
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs leading-5">
        <dt className="text-muted">Required action</dt>
        <dd className="whitespace-pre-wrap break-words font-medium text-foreground">{checkpoint.required_action}</dd>
        <dt className="text-muted">Submitted head</dt>
        <dd className="break-all font-mono" title={checkpoint.head_sha}>
          {checkpoint.head_sha.slice(0, 12)}
        </dd>
        <dt className="text-muted">Context</dt>
        <dd className="break-all">
          <a href={`#verification-${checkpoint.context_id}`} className="font-mono text-primary hover:underline">
            {checkpoint.context_id}
          </a>
        </dd>
        <dt className="text-muted">Replay</dt>
        <dd>{state.retry}</dd>
      </dl>
      {checkpoint.grounds.length > 0 && (
        <VerificationCheckpointGrounds
          taskId={item.task.id}
          contextId={checkpoint.context_id}
          grounds={checkpoint.grounds}
          className="leading-5 text-foreground"
        />
      )}
      {operations.length > 0 ? (
        <div className="space-y-1 rounded border border-border bg-surface/60 p-2 text-xs leading-5 text-muted">
          <p className="font-medium text-foreground">Typed disposition required</p>
          <p>
            Recovery must record an applied, not applied or unknown disposition for{' '}
            <span className="font-mono">{operations.join(', ')}</span> through the authenticated recovery route. A
            free-text direction cannot authorize their replay.
          </p>
        </div>
      ) : (
        canOperateGates && (
          <Button
            variant="secondary"
            size="sm"
            disabled={!canRecoverWork || mutation.isPending}
            onClick={() => mutation.mutate()}
          >
            <RotateCcw aria-hidden />
            {mutation.isPending ? 'Recovering…' : 'Recover verification'}
          </Button>
        )
      )}
      {canOperateGates && !canRecoverWork && operations.length === 0 && (
        <p className="text-xs text-muted">Work recovery capability is required.</p>
      )}
      {mutation.error != null && (
        <p role="alert" className="text-xs text-failure">
          {errorMessage(mutation.error, 'Could not recover the verification checkpoint.')}
        </p>
      )}
    </section>
  )
}

function WorkOrderRecoveryState({ item, state }: { item: ActivityItem; state: CurrentExecutionState }) {
  const { order } = state
  const canOperateGates = useWorkspaceCapability('operate_gates')
  const canRecoverWork = useWorkspaceCapability('recover_work')
  const canConfirmDocuments = useWorkspaceCapability('confirm_documents')
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const requestId = useRef(crypto.randomUUID())
  const drawerId = useId()
  const directionRef = useRef<HTMLTextAreaElement>(null)
  const [checkoutResolved, setCheckoutResolved] = useState(false)
  const requestedDecision = order.checkpoint?.decision_request?.trim() ?? ''
  const authorityConflict = order.checkpoint?.class === 'authority_conflict'
  const citedDocuments = citedDocumentsOf(order.checkpoint?.citations ?? [])
  const citedDecisions = citedDecisionsOf(order.checkpoint?.citations ?? [])
  // A card that cites a decision takes the server's answer: the direction is
  // present only once every citation is answered and no proposal is left.
  const citesDecision = authorityConflict && citedDecisions.length > 0
  const resolvedDirection = citesDecision
    ? (order.checkpoint?.suggested_direction ?? '')
    : checkpointResolvedDirection(order.checkpoint?.class, citedDocuments)
  const [direction, setDirection] = useState(resolvedDirection)
  const suggestedDirection = useRef(resolvedDirection)
  const [directionOutdated, setDirectionOutdated] = useState(false)
  const [attachingContext, setAttachingContext] = useState(false)
  const [drawerOpen, setDrawerOpen] = useState(false)
  const [focusDirection, setFocusDirection] = useState(false)
  // 'resuming' follows a successful confirm-and-resume until refreshed task
  // detail arrives; the server's work-order clock recovers an answered
  // conflict on its next tick (req-260820-394cac AC-2.6).
  const [resume, setResume] = useState<'idle' | 'resuming' | 'refreshed'>('idle')
  const [now, setNow] = useState(Date.now())
  useEffect(() => {
    if (state.kind !== 'retry_pending') return
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [state.kind])
  // A document card fills an empty direction. A card that cites a decision also
  // replaces its own untouched suggestion when the server's changes, and marks
  // a direction the person wrote for review instead of changing it.
  useEffect(() => {
    const previous = suggestedDirection.current
    if (previous === resolvedDirection) return
    suggestedDirection.current = resolvedDirection
    if (!direction.trim() || (citesDecision && direction === previous)) {
      setDirection(resolvedDirection)
    } else if (citesDecision) {
      setDirectionOutdated(true)
    }
  }, [resolvedDirection, direction, citesDecision])
  useEffect(() => {
    if (!drawerOpen || !focusDirection) return
    directionRef.current?.focus()
    setFocusDirection(false)
  }, [drawerOpen, focusDirection])
  const answered = citesDecision
    ? resolvedDirection !== ''
    : authorityConflict && citedDocuments.length > 0 && citedDocuments.every(isAnswered)
  // A refreshed order that is still released and not answered is an AC-2.7
  // case: the operator recovers it, so the drawer opens on the recovery form.
  useEffect(() => {
    if (resume !== 'refreshed' || answered) return
    setResume('idle')
    setDrawerOpen(true)
  }, [resume, answered])
  const checkpointReleased = order.last_failure_message === 'operator checkpoint reached'
  const mutation = useMutation({
    mutationFn: () => recoverWorkOrder(workspace, order.id, requestId.current, direction.trim() || undefined),
    onMutate: (): MutationWorkspace => ({ workspace }),
    onSuccess: (_data, _variables, started) => {
      if (started) void queryClient.invalidateQueries({ queryKey: taskDetailQueryKey(started.workspace, item.task.id) })
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
    },
  })
  // A document confirmation changes the versions every confirm control reads,
  // so those controls stay disabled until task detail is read again. A failed
  // read keeps the old projection mounted; it is offered a read-only retry and
  // never re-enables confirmation (component-web-task-surfaces).
  const [projection, setProjection] = useState<'current' | 'refreshing' | 'stale'>('current')
  const refreshProjection = async () => {
    setProjection('refreshing')
    try {
      await queryClient.invalidateQueries(
        { queryKey: taskDetailQueryKey(workspace, item.task.id) },
        { throwOnError: true },
      )
      setProjection('current')
      return true
    } catch {
      setProjection('stale')
      return false
    }
  }
  const refreshDocumentFamilies = async () => {
    const [current] = await Promise.all([
      refreshProjection(),
      queryClient.invalidateQueries({ queryKey: ['pending-proposals', workspace] }),
      queryClient.invalidateQueries({ queryKey: ['requirements', workspace] }),
      queryClient.invalidateQueries({ queryKey: ['system-designs', workspace] }),
    ])
    return current
  }
  // Confirms or dismisses one proposed replacement of a cited decision on the
  // decision routes. Every act stays locked until task detail is read again,
  // so a competing proposal is never offered from the state before the act.
  const decideProposal = useMutation({
    mutationFn: ({ id, action }: { id: string; action: 'confirm' | 'dismiss' }) =>
      resolveDecision(workspace, id, action),
    onMutate: () => setProjection('refreshing'),
    onSettled: () =>
      Promise.all([
        refreshDocumentFamilies(),
        queryClient.invalidateQueries({ queryKey: decisionsQueryKey(workspace) }),
        queryClient.invalidateQueries({ queryKey: ['activity'] }),
      ]),
  })
  const retryProjection = async () => {
    if (await refreshProjection()) setResume((current) => (current === 'resuming' ? 'refreshed' : current))
  }
  // One Confirm acts on the versions this card shows. A refresh that changes
  // them ends an opening that was not sent yet.
  const [confirming, setConfirming] = useState('')
  const shownDocument = citedDocuments.find((document) => document.key === confirming)
  const place = `checkpoint:${workspace}:${item.task.id}:${order.id}`
  const confirm = useVersionConfirm({
    place,
    allowed: canConfirmDocuments,
    shown: shownDocument ? shownVersions(shownDocument) : null,
    onSend: () => setProjection('refreshing'),
    // Another task can take this card's place while a confirm runs. Its own
    // refresh unlocks it, and the confirmed task's reads refresh as well.
    refresh: (target, { here }) =>
      Promise.all([
        refreshDocumentFamilies(),
        !here &&
          Promise.all(
            ['task', 'pending-proposals', 'requirements', 'system-designs'].map((family) =>
              queryClient.invalidateQueries({ queryKey: [family, target.workspace] }),
            ),
          ),
      ]),
  })
  // Competing replacements of one decision are never picked in bulk, so a card
  // that cites a decision has no confirm and resume.
  const bulk = authorityConflict && !citesDecision ? bulkConfirmation(citedDocuments) : undefined
  // The plan whose requirement edits the person reads before it runs.
  const [previewing, setPreviewing] = useState<BulkConfirmation>()
  // Confirm and resume: the click's plan is frozen, confirmations run in
  // ascending version order per document with If-Match advancing from the
  // version confirmed before, and nothing calls the recovery route.
  const confirmAll = useMutation({
    mutationFn: async (plan: BulkConfirmation) => {
      for (const step of plan.documents) {
        let expected = step.expected
        for (const version of step.versions) {
          await (step.kind === 'requirement'
            ? confirmRequirementVersion(workspace, step.id, version, expected)
            : confirmSystemDesignVersion(workspace, step.id, version, expected))
          expected = version
        }
      }
    },
    onMutate: () => {
      setPreviewing(undefined)
      setProjection('refreshing')
    },
    onSuccess: () => setResume('resuming'),
    onSettled: async (_data, error) => {
      const current = await refreshDocumentFamilies()
      if (error == null && current) setResume('refreshed')
    },
  })
  const documentDecisionPending =
    confirm.busy || confirmAll.isPending || decideProposal.isPending || projection !== 'current'
  // On a card that cites a decision, a proposal act and a recovery exclude each
  // other: neither starts while the other runs, and a recovery also waits until
  // the state after an act has been read. A card that cites documents only
  // keeps both available.
  const proposalActsLocked = documentDecisionPending || (citesDecision && mutation.isPending)
  const recoveryLocked = citesDecision && documentDecisionPending
  const projectionAlert = projection === 'stale' && (
    <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-failure">
      <span>
        {citesDecision
          ? 'Could not refresh this task after your decision. Refresh it before you decide again.'
          : 'Could not refresh this task after the confirmation. Refresh it before confirming again.'}
      </span>
      <Button variant="secondary" size="sm" onClick={() => void retryProjection()}>
        <RotateCcw aria-hidden /> Refresh
      </Button>
    </div>
  )

  if (state.kind === 'retry_pending') {
    return (
      <div className="space-y-1 rounded-lg border border-primary/25 bg-primary-soft/40 px-3 py-2.5 text-xs text-muted">
        <p className="flex items-center gap-2 font-medium text-foreground">
          <Clock3 className="size-4 text-primary" aria-hidden />
          {order.next_retry_at ? `Retrying in ${retryCountdown(order.next_retry_at, now)}` : 'Retrying automatically'}
        </p>
        <p>
          Conveyor will start the next attempt automatically. No recovery action is available while this retry is
          pending.
        </p>
      </div>
    )
  }

  const checkoutBlocked = state.kind === 'checkout_blocked'
  const actionLabel =
    state.action === 'retry_implementation' || checkoutBlocked ? 'Retry implementation' : 'Recover work order'
  const recoveryFormValid =
    !mutation.isPending &&
    (!checkoutBlocked || checkoutResolved) &&
    (!checkpointReleased || direction.trim().length > 0)
  const recoveryForm = (
    <>
      <div className="space-y-2 text-xs leading-5 text-muted">
        {checkpointReleased && citesDecision ? (
          <DecisionConflictGuidance
            answered={answered}
            proposed={[...citedDecisions, ...citedDocuments].some((cited) => cited.proposals.length > 0)}
          />
        ) : checkpointReleased && authorityConflict && citedDocuments.length > 0 ? (
          <AuthorityConflictGuidance documents={citedDocuments} />
        ) : checkpointReleased ? (
          <p>
            A decision is required before this work can continue. Recovery without direction will repeat the checkpoint.
          </p>
        ) : (
          <p>You can add an optional instruction for the next attempt.</p>
        )}
        {checkpointReleased && !requestedDecision && order.progress?.trim() && (
          <div className="space-y-1.5">
            <p className="font-medium text-foreground">Agent checkpoint message</p>
            <pre className="max-h-48 overflow-auto whitespace-pre-wrap rounded border border-edge bg-surface p-2 font-sans text-sm text-foreground">
              {order.progress}
            </pre>
          </div>
        )}
        {checkpointReleased && authorityConflict && (
          <section className="space-y-2" aria-label="Authority conflict references">
            <p className="font-medium text-foreground">Authority in question</p>
            {citesDecision &&
              citedDecisions.map((decision) => (
                <CitedDecisionBlock
                  key={decision.id}
                  decision={decision}
                  canDecide={canConfirmDocuments}
                  active={decideProposal.variables}
                  isPending={proposalActsLocked}
                  inFlight={decideProposal.isPending}
                  error={decideProposal.error}
                  onDecide={(id, action) => decideProposal.mutate({ id, action })}
                />
              ))}
            {citedDocuments.map((document) => (
              <CitedDocumentBlock
                key={document.key}
                document={document}
                canConfirm={canConfirmDocuments}
                isPending={proposalActsLocked}
                sent={confirm.sending || projection !== 'current' ? confirm.lastSent : undefined}
                onConfirm={(version) => {
                  const [first] = document.citations
                  setConfirming(document.key)
                  confirm.start({
                    workspace,
                    kind: first.document_kind,
                    id: first.document_id,
                    title: documentName(document),
                    version,
                    versions: shownVersions(document),
                  })
                }}
              />
            ))}
          </section>
        )}
        <div className="flex flex-wrap items-center justify-between gap-2 rounded border border-border bg-surface/60 p-2">
          <span>
            <span className="font-medium text-foreground">Attached context: </span>
            {(item.task.context?.requirements?.length ?? 0) + (item.task.context?.designs?.length ?? 0) === 0
              ? 'None'
              : `${item.task.context?.requirements?.length ?? 0} requirement(s), ${item.task.context?.designs?.length ?? 0} design document(s)`}
          </span>
          {canOperateGates && (
            <Button variant="secondary" size="sm" onClick={() => setAttachingContext(true)}>
              <Link2 aria-hidden /> Attach context
            </Button>
          )}
        </div>
        <label className="block space-y-1.5">
          <span className="font-medium text-foreground">Operator direction</span>
          <textarea
            ref={directionRef}
            aria-label="Operator direction"
            maxLength={4096}
            rows={4}
            value={direction}
            onChange={(event) => {
              setDirection(event.target.value)
              setDirectionOutdated(false)
            }}
            placeholder="State the decision or instruction the agent should follow."
            className="w-full resize-y rounded-md border border-edge bg-surface px-3 py-2 text-sm text-foreground outline-none placeholder:text-faint focus-visible:ring-2 focus-visible:ring-primary"
          />
        </label>
        {directionOutdated && (
          <p role="status" className="text-attention">
            The cited decisions changed after you wrote this direction. Read it again before you recover the order.
          </p>
        )}
      </div>
      {order.last_failure_detail && (
        <details className="text-xs text-muted">
          <summary className="cursor-pointer rounded-sm focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary">
            Show technical details
          </summary>
          <pre className="mt-2 max-h-48 overflow-auto whitespace-pre-wrap rounded border border-edge bg-surface p-2 font-mono">
            {order.last_failure_detail}
          </pre>
        </details>
      )}
      {checkoutBlocked && (
        <div className="space-y-2 text-xs leading-5 text-muted">
          <p>
            Review the affected files, then commit, stash, or otherwise resolve those changes in the primary checkout.
            Conveyor will not clean, commit, stash, or discard them.
          </p>
          <label className="flex cursor-pointer items-start gap-2 rounded border border-border bg-surface/60 p-2 focus-within:outline-2 focus-within:outline-offset-2 focus-within:outline-primary">
            <input
              type="checkbox"
              className="mt-0.5 size-4 accent-primary"
              checked={checkoutResolved}
              onChange={(event) => setCheckoutResolved(event.target.checked)}
            />
            <span>I resolved the primary checkout changes.</span>
          </label>
        </div>
      )}
      <Button
        variant="secondary"
        size="sm"
        disabled={!canRecoverWork || !recoveryFormValid || recoveryLocked}
        onClick={() => mutation.mutate()}
      >
        <RotateCcw aria-hidden />
        {mutation.isPending ? 'Retrying…' : actionLabel}
      </Button>
      {!canRecoverWork && <p className="text-xs text-muted">Work recovery capability is required.</p>}
      {mutation.error != null && (
        <p className="text-xs text-failure">{readableError(mutation.error, 'Something went wrong. Try again.')}</p>
      )}
      {attachingContext && <TaskContextAttachmentDialog task={item.task} onClose={() => setAttachingContext(false)} />}
    </>
  )

  // Outside the drawer, which a person can close while a confirm runs. It names
  // the document, because two cited documents can have the same version waiting.
  const confirmNotice = confirm.notice && (
    <div className="text-xs">
      <p className="break-words font-medium text-foreground">
        {confirm.lastSent && `${confirm.lastSent.title} · `}
        {confirm.notice.title}
      </p>
      {confirm.notice.body}
    </div>
  )

  if (!requestedDecision) {
    return (
      <section aria-label="Work order recovery" className="space-y-3 rounded-lg border border-border bg-card px-3 py-3">
        {confirm.dialog}
        <div className="flex items-start gap-2">
          <TriangleAlert className="mt-0.5 size-4 shrink-0 text-attention" aria-hidden />
          <div className="min-w-0 space-y-1 text-xs leading-5 text-muted">
            <p data-confirm-heading={place} tabIndex={-1} className="font-medium text-attention outline-none">
              {state.title}
            </p>
            <p>{state.nextAction}</p>
          </div>
        </div>
        {confirmNotice}
        {projectionAlert}
        {recoveryForm}
      </section>
    )
  }

  // component-web-task-surfaces, Implementation checkpoints: a decision request
  // renders as one row (the server label, the request clamped to two lines,
  // Review, and at most one primary act) over a drawer holding the rest
  // (req-260820-394cac AC-1.2).
  const resuming = resume === 'resuming' || (resume === 'refreshed' && answered)
  const confirmLabel =
    bulk == null
      ? ''
      : bulk.count === 1
        ? `Confirm v${bulk.documents.find((step) => step.versions.length > 0)?.versions[0]} & resume`
        : `Confirm ${bulk.count} revisions & resume`
  return (
    <section
      aria-label="Checkpoint decision and recovery"
      className="space-y-3 rounded-lg border border-border bg-card px-3 py-3"
    >
      {confirm.dialog}
      {previewing && canConfirmDocuments && (
        <BulkConfirmDialog
          plan={previewing}
          workspace={workspace}
          titles={
            new Map(citedDocuments.map((document) => [document.citations[0].document_id, documentName(document)]))
          }
          // A refresh that changes the versions ends this preview, because the
          // person has not read the new ones.
          current={bulk != null && samePlan(previewing, bulk)}
          onClose={() => setPreviewing(undefined)}
          onConfirm={() => confirmAll.mutate(previewing)}
        />
      )}
      <div className="flex flex-wrap items-start gap-x-3 gap-y-2">
        <span aria-hidden className="mt-1.5 size-2 shrink-0 rounded-full bg-attention-dot" />
        <div className="min-w-0 flex-1 basis-56 leading-5">
          <p data-confirm-heading={place} tabIndex={-1} className="text-sm font-semibold text-foreground outline-none">
            {state.title}
          </p>
          <p
            data-testid="checkpoint-decision-request"
            className={cn('whitespace-pre-wrap break-words text-xs text-muted', !drawerOpen && 'line-clamp-2')}
          >
            {requestedDecision}
          </p>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            variant="secondary"
            size="sm"
            aria-expanded={drawerOpen}
            aria-controls={drawerId}
            onClick={() => setDrawerOpen((open) => !open)}
          >
            Review
          </Button>
          {resuming ? (
            <p role="status" className="flex items-center gap-1.5 text-xs font-medium text-positive">
              <Check className="size-4" aria-hidden /> Confirmed — resuming
            </p>
          ) : bulk != null ? (
            // The right is checked inside this branch, so a person without it
            // gets no Respond button for a decision that is not theirs.
            canConfirmDocuments && (
              <Button
                size="sm"
                disabled={documentDecisionPending}
                onClick={() => (previewedEdits(bulk).length > 0 ? setPreviewing(bulk) : confirmAll.mutate(bulk))}
              >
                <Check aria-hidden />
                {confirmAll.isPending ? 'Confirming…' : confirmLabel}
              </Button>
            )
          ) : (
            <Button
              size="sm"
              onClick={() => {
                setDrawerOpen(true)
                setFocusDirection(true)
              }}
            >
              Respond
            </Button>
          )}
        </div>
      </div>
      {confirmNotice}
      {projectionAlert}
      {confirmAll.error != null && (
        <p role="alert" className="text-xs text-failure">
          {errorMessage(confirmAll.error, 'Could not confirm the cited revisions.')}
        </p>
      )}
      <div id={drawerId} hidden={!drawerOpen} className="space-y-3 border-t border-border pt-3">
        <div className="space-y-2 text-xs leading-5 text-muted">
          {checkpointReleased && order.progress?.trim() && (
            <details>
              <summary className="cursor-pointer rounded-sm focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary">
                Show full progress report
              </summary>
              <pre className="mt-2 max-h-48 overflow-auto whitespace-pre-wrap rounded border border-edge bg-surface p-2 font-sans text-sm text-foreground">
                {order.progress}
              </pre>
            </details>
          )}
        </div>
        {recoveryForm}
      </div>
    </section>
  )
}

function isAnswered(document: CitedDocument) {
  return document.newerConfirmed && document.proposals.length === 0
}

interface BulkConfirmation {
  count: number
  documents: Array<{
    id: string
    kind: WorkOrderCheckpointDocumentCitation['document_kind']
    expected: number
    versions: number[]
  }>
}

// The cited documents' pending proposals that one confirm-and-resume act
// decides (component-web-task-surfaces, Implementation checkpoints). It is
// offered only when every cited document carries pending proposals with known
// versions and a known current confirmed version; otherwise the decision
// belongs in the drawer.
function bulkConfirmation(documents: CitedDocument[]): BulkConfirmation | undefined {
  if (documents.length === 0) return undefined
  const steps: BulkConfirmation['documents'] = []
  for (const document of documents) {
    const versions = document.proposals.flatMap((proposal) => (proposal.version == null ? [] : [proposal.version]))
    if (
      versions.length === 0 ||
      versions.length !== document.proposals.length ||
      !Number.isFinite(document.currentConfirmedVersion)
    )
      return undefined
    const [first] = document.citations
    steps.push({
      id: first.document_id,
      kind: first.document_kind,
      expected: document.currentConfirmedVersion,
      versions: [...versions].sort((left, right) => left - right),
    })
  }
  const count = steps.reduce((total, step) => total + step.versions.length, 0)
  return { count, documents: steps }
}

interface PreviewedEdit {
  id: string
  // The confirmed version, or 0 when the requirement has none yet.
  confirmed: number
  // The pending version that this act confirms just before, if any.
  after?: number
  version: number
}

// Every requirement edit of the plan, in the order of its confirms. Each one is
// compared with the version that is current when its own confirm runs, because
// a later refusal leaves the earlier versions confirmed.
function previewedEdits(plan: BulkConfirmation): PreviewedEdit[] {
  return plan.documents
    .filter((step) => step.kind === 'requirement')
    .flatMap((step) =>
      step.versions.flatMap((version, index) =>
        index > 0
          ? [{ id: step.id, confirmed: step.expected, after: step.versions[index - 1], version }]
          : step.expected > 0
            ? [{ id: step.id, confirmed: step.expected, version }]
            : [],
      ),
    )
}

const editKey = ({ id, version }: PreviewedEdit) => `${id}:${version}`

function samePlan(left: BulkConfirmation, right: BulkConfirmation) {
  return JSON.stringify(left) === JSON.stringify(right)
}

function BulkConfirmDialog({
  plan,
  workspace,
  titles,
  current,
  onClose,
  onConfirm,
}: {
  plan: BulkConfirmation
  workspace: string
  titles: Map<string, string>
  current: boolean
  onClose: () => void
  onConfirm: () => void
}) {
  const edits = previewedEdits(plan)
  const [fresh, setFresh] = useState<Record<string, boolean>>({})
  const ready = current && edits.every((edit) => fresh[editKey(edit)])
  return (
    <Dialog label="Confirm the cited revisions" className="max-w-2xl" onClose={onClose}>
      <div className="border-b border-border px-5 py-4">
        <h2 className="font-semibold">Confirm the cited revisions and resume?</h2>
        <p className="mt-1 text-sm text-muted">
          Read what each requirement edit affects first.
          {edits.length > 1 &&
            ' Conveyor confirms the versions in this order and stops at the first refusal. The versions before it stay confirmed.'}
        </p>
      </div>
      <div className="space-y-4 px-5 py-4">
        {edits.map((edit) => (
          <div key={editKey(edit)} className="min-w-0 space-y-2">
            <p className="break-words text-sm font-medium">
              {titles.get(edit.id) ?? edit.id} · version {edit.version}
              <span className="font-normal text-muted">, compared with version {edit.after ?? edit.confirmed}</span>
            </p>
            <BulkEditPreview edit={edit} workspace={workspace} onFresh={setFresh} />
          </div>
        ))}
        {!current && (
          <p role="alert" className="text-sm text-failure">
            The cited documents changed. Close this and review them again.
          </p>
        )}
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button disabled={!ready} onClick={onConfirm}>
            <Check aria-hidden /> Confirm and resume
          </Button>
        </div>
      </div>
    </Dialog>
  )
}

function BulkEditPreview({
  edit,
  workspace,
  onFresh,
}: {
  edit: PreviewedEdit
  workspace: string
  onFresh: Dispatch<SetStateAction<Record<string, boolean>>>
}) {
  const key = editKey(edit)
  const report = useCallback((fresh: boolean) => onFresh((known) => ({ ...known, [key]: fresh })), [onFresh, key])
  return (
    <RequirementEditImpactPreview
      edit={{ workspace, id: edit.id, base: edit.confirmed, after: edit.after, candidate: { version: edit.version } }}
      onFresh={report}
    />
  )
}

// One cited document of an authority-conflict checkpoint. A checkpoint cites
// clauses, so one document can appear under several sections or versions; the
// card decides per document (component-web-task-surfaces, Implementation
// checkpoints): its newer-confirmed state holds only when every citation of it
// is newer-confirmed, and each pending proposal appears once.
interface CitedDocument {
  key: string
  citations: WorkOrderCheckpointDocumentCitation[]
  currentConfirmedVersion: number
  newerConfirmed: boolean
  proposals: WorkOrderCheckpointPendingProposal[]
}

export function citedDocumentsOf(citations: WorkOrderCheckpointCitation[]): CitedDocument[] {
  const documents = new Map<string, CitedDocument>()
  for (const citation of citations) {
    if (citation.document_kind === 'decision') continue
    const key = `${citation.document_kind}:${citation.document_id}`
    const document = documents.get(key)
    if (!document) {
      documents.set(key, {
        key,
        citations: [citation],
        currentConfirmedVersion: citation.current_confirmed_version,
        newerConfirmed: citation.newer_confirmed,
        proposals: [...citation.pending_proposals],
      })
      continue
    }
    document.citations.push(citation)
    document.currentConfirmedVersion = Math.max(document.currentConfirmedVersion, citation.current_confirmed_version)
    document.newerConfirmed &&= citation.newer_confirmed
    for (const proposal of citation.pending_proposals) {
      if (!document.proposals.some((seen) => seen.version === proposal.version)) document.proposals.push(proposal)
    }
  }
  for (const document of documents.values()) {
    document.proposals.sort((left, right) => (left.version ?? 0) - (right.version ?? 0))
  }
  return [...documents.values()]
}

// One cited decision, however many of its clauses a checkpoint cites. Its
// proposals are the decisions that would replace it, each under its own ID,
// because none has a version.
interface CitedDecision {
  id: string
  title: string
  citations: WorkOrderCheckpointDecisionCitation[]
  successor?: string
  proposals: WorkOrderCheckpointDecisionProposal[]
}

export function citedDecisionsOf(citations: WorkOrderCheckpointCitation[]): CitedDecision[] {
  const decisions = new Map<string, CitedDecision>()
  for (const citation of citations) {
    if (citation.document_kind !== 'decision') continue
    const decision = decisions.get(citation.document_id)
    if (decision) {
      decision.citations.push(citation)
      continue
    }
    decisions.set(citation.document_id, {
      id: citation.document_id,
      title: citation.document_title,
      citations: [citation],
      successor: citation.confirmed_successor_id,
      proposals: citation.pending_proposals,
    })
  }
  return [...decisions.values()]
}

// The versions a confirm of this document depends on, over all its citations.
function shownVersions(document: CitedDocument) {
  return { expected: document.currentConfirmedVersion, pending: document.proposals }
}

export function documentName(document: CitedDocument) {
  return document.citations[0].document_title || document.citations[0].document_id
}

function nameList(documents: CitedDocument[]) {
  const names = documents.map(documentName)
  return names.length <= 2 ? names.join(' and ') : `${names.slice(0, -1).join(', ')}, and ${names[names.length - 1]}`
}

// The cited documents with pending proposals ask for a confirmation; the rest
// ask for authorship (req-260820-394cac AC-3.2). Either decision is made on the
// documents themselves, and recovery with direction follows it.
function AuthorityConflictGuidance({ documents }: { documents: CitedDocument[] }) {
  const pending = documents.filter((document) => document.proposals.length > 0)
  const unproposed = documents.filter((document) => document.proposals.length === 0)
  if (pending.length === 0) {
    return (
      <p>
        No cited document has a pending revision. Author a revision of {nameList(unproposed)}, then recover the order
        with direction.
      </p>
    )
  }
  return (
    <div className="space-y-1">
      <p>
        Confirm or dismiss the pending {pending.length === 1 ? 'revision' : 'revisions'} of {nameList(pending)}. That
        decision settles the conflict; recover the order with direction after it.
      </p>
      {unproposed.length > 0 && (
        <p>No revision is waiting for {nameList(unproposed)}. Author one if the conflict remains.</p>
      )}
    </div>
  )
}

// What a stop that cites a decision needs next. Only an implementation
// continues without a person, as the server's own statement says.
function DecisionConflictGuidance({ answered, proposed }: { answered: boolean; proposed: boolean }) {
  if (answered)
    return (
      <p>
        Each cited item has a confirmed replacement. A stopped implementation continues by itself. You can also recover
        the order with the direction below.
      </p>
    )
  if (proposed)
    return (
      <p>
        Confirm or dismiss each proposal. A stopped implementation continues by itself once every conflict has an answer
        and no proposal is left. A dismissal does not answer the conflict.
      </p>
    )
  return (
    <p>
      No proposal is waiting, and a cited item has no confirmed replacement. Propose one, or write a direction and
      recover the order.
    </p>
  )
}

function checkpointResolvedDirection(checkpointClass: string | undefined, documents: CitedDocument[]) {
  if (
    checkpointClass !== 'authority_conflict' ||
    documents.length === 0 ||
    !documents.every((item) => item.newerConfirmed)
  )
    return ''
  const versions = documents
    .map((document) => `${document.citations[0].document_id} v${document.currentConfirmedVersion}`)
    .join(', ')
  return `Continue under the newly confirmed authority: ${versions}.`
}

function CitedDocumentBlock({
  document,
  canConfirm,
  isPending,
  sent,
  onConfirm,
}: {
  document: CitedDocument
  canConfirm: boolean
  isPending: boolean
  sent: VersionConfirmTarget | undefined
  onConfirm: (version: number) => void
}) {
  const { workspace } = useWorkspaceSelection()
  const [first] = document.citations
  return (
    <div className="space-y-2 rounded border border-border bg-surface/60 p-2">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div>
          {first.document_kind === 'requirement' ? (
            <Link
              to="/w/$workspaceId/requirements"
              params={{ workspaceId: workspace }}
              search={{ requirement: first.document_id }}
              hash={first.statement_or_section_id?.toLowerCase()}
              className="font-medium text-primary hover:underline"
            >
              {documentName(document)}
            </Link>
          ) : (
            <Link
              to="/w/$workspaceId/system-design"
              params={{ workspaceId: workspace }}
              search={{ document: first.document_id }}
              className="font-medium text-primary hover:underline"
            >
              {documentName(document)}
            </Link>
          )}
          <ul aria-label={`Citations of ${documentName(document)}`} className="text-muted">
            {document.citations.map((citation) => (
              <li key={`${citation.cited_version}:${citation.statement_or_section_id ?? ''}`}>
                Cited v{citation.cited_version}
                {citation.statement_or_section_id
                  ? ` · ${citation.statement_or_section_id}`
                  : ' · document-level reference'}
              </li>
            ))}
          </ul>
        </div>
        <Badge variant={document.newerConfirmed ? 'positive' : 'attention'}>
          {document.newerConfirmed
            ? `Now confirmed at v${document.currentConfirmedVersion}`
            : `Still confirmed at v${document.currentConfirmedVersion}`}
        </Badge>
      </div>
      {document.proposals.length === 0 ? (
        <p className="text-xs text-muted">No revision is waiting for a decision. Author one if the conflict remains.</p>
      ) : (
        <div className="space-y-2">
          <p className="text-xs font-medium text-attention">
            {document.proposals.length === 1
              ? 'A revision is waiting for your decision.'
              : `${document.proposals.length} revisions are waiting for your decision.`}
          </p>
          <div className="space-y-2">
            {document.proposals.map((proposal) => {
              const { version } = proposal
              return (
                <div key={version ?? 0} className="flex flex-wrap items-center gap-2">
                  {canConfirm && (
                    <Button
                      size="sm"
                      data-confirm-trigger={confirmTriggerKey(first.document_kind, first.document_id, version)}
                      disabled={isPending || version == null}
                      onClick={() => version != null && onConfirm(version)}
                    >
                      <Check aria-hidden />
                      {sent?.id === first.document_id && sent.version === version
                        ? 'Confirming…'
                        : `Confirm v${version}`}
                    </Button>
                  )}
                  {canConfirm && (
                    <Link
                      to="/w/$workspaceId/inbox"
                      params={{ workspaceId: workspace }}
                      search={{ document: first.document_id, tier: first.document_kind }}
                      className="text-xs font-medium text-primary hover:underline"
                    >
                      Review or dismiss v{proposal.version}
                    </Link>
                  )}
                  {proposal.version != null && (
                    <CheckpointProposalDiff
                      kind={first.document_kind}
                      documentId={first.document_id}
                      baseVersion={document.currentConfirmedVersion}
                      proposedVersion={proposal.version}
                    />
                  )}
                </div>
              )
            })}
          </div>
        </div>
      )}
    </div>
  )
}

function CitedDecisionBlock({
  decision,
  canDecide,
  active,
  isPending,
  inFlight,
  error,
  onDecide,
}: {
  decision: CitedDecision
  canDecide: boolean
  active: { id: string; action: 'confirm' | 'dismiss' } | undefined
  isPending: boolean
  inFlight: boolean
  error: Error | null
  onDecide: (id: string, action: 'confirm' | 'dismiss') => void
}) {
  const { workspace } = useWorkspaceSelection()
  const acting = (id: string, action: 'confirm' | 'dismiss') =>
    inFlight && active?.id === id && active.action === action
  return (
    <div className="space-y-2 rounded border border-border bg-surface/60 p-2">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <Link
            to="/w/$workspaceId/decisions/$decisionId"
            params={{ workspaceId: workspace, decisionId: decision.id }}
            className="break-words font-medium text-primary hover:underline"
          >
            {decision.id} · {decision.title}
          </Link>
          <ul aria-label={`Citations of ${decision.id}`} className="text-muted">
            {decision.citations.map((citation, index) => (
              <li key={index}>
                {citation.statement_or_section_id
                  ? `Cited clause ${citation.statement_or_section_id}`
                  : 'Cited as a whole'}
              </li>
            ))}
          </ul>
        </div>
        <Badge variant={decision.successor ? 'positive' : 'attention'}>
          {decision.successor ? `Replaced by ${decision.successor}` : 'No confirmed replacement'}
        </Badge>
      </div>
      {decision.proposals.length === 0 ? (
        !decision.successor && <p>No proposal to replace this decision is waiting.</p>
      ) : (
        <ul aria-label={`Proposals to replace ${decision.id}`} className="space-y-2">
          {decision.proposals.map((proposal) => (
            <li key={proposal.id} className="space-y-1">
              <p className="break-words text-foreground">
                <span className="font-medium">{proposal.id}</span> · <span>{proposal.title}</span>
              </p>
              {!proposal.can_confirm && proposal.confirm_withheld_reason && <p>{proposal.confirm_withheld_reason}</p>}
              {canDecide && (
                <div className="flex flex-wrap items-center gap-2">
                  {proposal.can_confirm && (
                    <Button size="sm" disabled={isPending} onClick={() => onDecide(proposal.id, 'confirm')}>
                      <Check aria-hidden />
                      {acting(proposal.id, 'confirm') ? 'Confirming' : 'Confirm'} {proposal.id}
                    </Button>
                  )}
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={isPending}
                    onClick={() => onDecide(proposal.id, 'dismiss')}
                  >
                    <X aria-hidden />
                    {acting(proposal.id, 'dismiss') ? 'Dismissing' : 'Dismiss'} {proposal.id}
                  </Button>
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
      {!canDecide && decision.proposals.length > 0 && <p>Document confirmation capability is required.</p>}
      {error != null && !inFlight && active && (
        <DecisionActError decision={decision} id={active.id} action={active.action} error={error} />
      )}
    </div>
  )
}

function DecisionActError({
  decision,
  id,
  action,
  error,
}: {
  decision: CitedDecision
  id: string
  action: 'confirm' | 'dismiss'
  error: Error
}) {
  if (!decision.proposals.some((proposal) => proposal.id === id)) return null
  return (
    <p role="alert" className="text-xs text-failure">
      {errorMessage(error, `Could not ${action} ${id}.`)}
    </p>
  )
}
