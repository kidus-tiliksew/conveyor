import { AlertTriangle, Check, ChevronRight, X } from 'lucide-react'
import { type ReactNode, useEffect, useRef, useState } from 'react'
import type {
  ActivityItem,
  Job,
  VerificationCollection,
  VerificationEvidence,
  VerificationMetadata,
  WorkOrder,
  WorkOrderVerificationCheckpoint,
} from '../../lib/types'
import { absoluteTime, cn, duration } from '../../lib/utils'
import { pinDriftWarnings } from '../../lib/verification-drift'
import { EnvironmentPreviews } from '../feedback/environment-previews'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { useTaskVerification, useVerificationPages } from './use-task-detail'
import { JobProgress } from './implementation-entry'
import {
  sealedAttemptGroundIds,
  sealedAttemptGrounds,
  VerificationCheckpointGrounds,
  verificationAttemptAnchor,
} from './verification-checkpoint-grounds'
import {
  EvidenceImage,
  imageArtifactOf,
  useVerificationEvidence,
  VerificationObservationForm,
} from './verification-evidence'
import { CollectionPages } from './verification-stage'

// The verify stage is a structured result, not a narration, so like the
// review panel it gets its own timeline entry instead of the generic job
// card. The entry answers three questions at a glance — did it pass, which
// exercises and assertions ran, and did the pull request body publish — and
// keeps the collection pages behind a closed details fold.

type Outcome = 'passed' | 'failed' | 'needs_operator' | 'running' | 'queued' | 'pending'

function outcomeOf(context: VerificationMetadata | undefined, order: WorkOrder | undefined, job: Job): Outcome {
  const outcome = context?.metadata.outcome
  if (context?.metadata.sealed_at) {
    if (outcome === 'operator_action_required') return 'needs_operator'
    if (outcome === 'succeeded' || outcome === 'pass' || outcome === 'passed') return 'passed'
    return 'failed'
  }
  // A verify order released at its operator checkpoint waits on a person even
  // before any context was sealed (component-verification-service).
  if (order?.state === 'queued' && order.last_failure_message === 'operator checkpoint reached') return 'needs_operator'
  if (job.state === 'running' || order?.state === 'claimed') return 'running'
  if (job.state === 'failed') return 'failed'
  if (order?.state === 'queued') return 'queued'
  return 'pending'
}

const outcomeBadge: Record<
  Outcome,
  { label: string; variant: 'positive' | 'failure' | 'attention' | 'accent' | 'default' }
> = {
  passed: { label: 'Passed', variant: 'positive' },
  failed: { label: 'Failed', variant: 'failure' },
  needs_operator: { label: 'Needs you', variant: 'attention' },
  running: { label: 'Running', variant: 'accent' },
  queued: { label: 'Queued', variant: 'default' },
  pending: { label: 'Pending', variant: 'default' },
}

export function verificationDot(outcome: Outcome) {
  return cn(
    'bg-edge',
    outcome === 'passed' && 'bg-positive',
    outcome === 'failed' && 'bg-failure',
    outcome === 'needs_operator' && 'bg-attention-dot',
    outcome === 'running' && 'animate-pulse bg-primary',
  )
}

function short(sha?: string) {
  return sha ? sha.slice(0, 7) : ''
}

function items(query: ReturnType<typeof useVerificationPages>) {
  return query.data?.pages.flatMap((page) => page.items) ?? []
}

// The most rows the server puts in one page.
const fullPageLimit = 50

// Reads a collection to its last page. A count from some of the pages would be
// false, so callers state one only when `complete` is true. A failed page
// stops the reading. Retry reads every page again, so the rows of two reads
// never add up to one count.
function useWholeCollection(taskId: string, contextId: string, collection: VerificationCollection) {
  const query = useVerificationPages(taskId, contextId, collection, fullPageLimit)
  const { hasNextPage, isFetching, error, fetchNextPage } = query
  useEffect(() => {
    // Two parts of the page can read one collection. The second one joins the
    // read that is under way and does not restart it.
    if (hasNextPage && !isFetching && !error) void fetchNextPage({ cancelRefetch: false })
  }, [hasNextPage, isFetching, error, fetchNextPage])
  return {
    items: items(query),
    complete: query.isSuccess && !hasNextPage && !isFetching,
    error: isFetching ? null : error,
    retry: () => void query.refetch(),
  }
}

// Exercises are the attempts a kit ran (one per fixture); an assertion's
// run_id names the attempt it belongs to, which is how the row gets a name
// a person recognises instead of a hash.
function exerciseName(attempt?: VerificationMetadata) {
  if (!attempt) return undefined
  return attempt.metadata.exercise_id || attempt.metadata.obligation_id || undefined
}

export function VerificationEntry({
  item,
  job,
  order,
  progress,
  footer,
  dotSlot,
}: {
  item: ActivityItem
  job: Job
  order?: WorkOrder
  // The running verifier's current progress report, beside its evidence.
  progress?: string
  footer?: ReactNode
  dotSlot?: (className: string) => ReactNode
}) {
  const summary = useTaskVerification(item.task.id)
  const first = summary.data?.pages[0]
  const contexts = summary.data?.pages.flatMap((page) => page.contexts?.items ?? []) ?? []
  const context =
    contexts.find((candidate) => order && candidate.metadata.work_order_id === order.id) ??
    (order ? undefined : contexts.find((candidate) => candidate.id === first?.current_context_id))
  const superseded = Boolean(context && first?.current_context_id && context.id !== first.current_context_id)
  // While no run covers the head under review, the summary names no current
  // run. A run of an earlier revision is still history then, so it folds and
  // says so like a replaced run.
  const earlierRevision = Boolean(
    context &&
      !first?.current_context_id &&
      first?.head_sha &&
      context.metadata.source_sha &&
      context.metadata.source_sha !== first.head_sha,
  )
  // An older run's context may sit on a later summary page: keep paging
  // until this entry finds its own or the pages run out. A failed page stops
  // the paging, which would otherwise cancel the retry at the merge gate.
  const { hasNextPage, isFetchingNextPage, fetchNextPage, error } = summary
  useEffect(() => {
    if (!context && summary.data && hasNextPage && !isFetchingNextPage && !error) void fetchNextPage()
  }, [context, summary.data, hasNextPage, isFetchingNextPage, error, fetchNextPage])
  const outcome = outcomeOf(context, order, job)
  const badge = outcomeBadge[outcome]
  const anchor = context ? `verification-${context.id}` : undefined
  // A run that waits on a person stays open even after a later run replaced
  // it, because its grounds ask for an act.
  const folded = (superseded || earlierRevision) && outcome !== 'needs_operator'
  return (
    <li className="relative pl-7" id={anchor}>
      {dotSlot?.(verificationDot(outcome))}
      <article
        aria-label="Verification"
        className={cn('rounded-lg bg-surface', (superseded || earlierRevision) && 'opacity-80')}
      >
        <div className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-2.5">
          <span className="text-sm font-semibold text-foreground">Verify</span>
          <Badge variant={badge.variant}>{badge.label}</Badge>
          {context?.metadata.source_sha && (
            <span className="font-mono text-[11px] text-muted" title={context.metadata.source_sha}>
              at {short(context.metadata.source_sha)}
            </span>
          )}
          {(superseded || earlierRevision) && (
            <span className="text-[11px] text-faint">superseded by a later revision</span>
          )}
          <time className="ml-auto text-[11px] text-faint">{absoluteTime(job.started_at ?? context?.at ?? '')}</time>
        </div>
        {summary.isPending && (
          <p role="status" className="px-4 py-3 text-sm text-muted">
            Loading verification…
          </p>
        )}
        {summary.error && (
          <p role="alert" className="px-4 py-3 text-sm text-attention">
            Verification could not be loaded: {summary.error.message}
          </p>
        )}
        {!summary.isPending && !summary.error && !context && (
          <p className="px-4 py-3 text-sm text-muted">
            {outcome === 'running' || outcome === 'queued'
              ? 'The verifier has not recorded a context yet.'
              : 'No verification context was recorded for this run.'}
          </p>
        )}
        {context &&
          (folded && anchor ? (
            <EarlierRunFold anchor={anchor}>
              <ContextBody taskId={item.task.id} context={context} outcome={outcome} order={order} />
            </EarlierRunFold>
          ) : (
            <ContextBody taskId={item.task.id} context={context} outcome={outcome} order={order} />
          ))}
        {/* The links are current and no part of the sealed record, so an entry
            that a later one replaced shows none. */}
        {context && !superseded && (
          <EnvironmentPreviews
            previews={first?.environment_previews}
            className="border-t border-border/60 px-4 py-2.5"
          />
        )}
        {progress && (
          <div className="pt-3">
            <JobProgress orderId={order?.id} progress={progress} />
          </div>
        )}
        {footer}
      </article>
    </li>
  )
}

// Whether the address points at this run or at a row inside it, such as a
// checkpoint ground's attempt.
function addressTargets(anchor: string) {
  let hash = window.location.hash.slice(1)
  try {
    hash = decodeURIComponent(hash)
  } catch {
    // A malformed address names no run.
  }
  return hash === anchor || hash.startsWith(`${anchor}-`)
}

// An earlier run that a later run replaced keeps its header, and its results
// are read only when a person opens them. Each run's results take five reads,
// so a task with many runs would otherwise send all of them with the page and
// slow the rest of it. A link to the run, or to a row in it, opens it.
function EarlierRunFold({ anchor, children }: { anchor: string; children: ReactNode }) {
  const [open, setOpen] = useState(() => addressTargets(anchor))
  useEffect(() => {
    const follow = () => {
      if (addressTargets(anchor)) setOpen(true)
    }
    follow()
    window.addEventListener('hashchange', follow)
    return () => window.removeEventListener('hashchange', follow)
  }, [anchor])
  return (
    // A named group, so the folds inside the results keep their own arrows.
    <details className="group/run" open={open} onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary className="flex cursor-pointer list-none select-none items-center gap-1.5 px-4 py-2 text-xs text-muted hover:text-foreground [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 transition-transform group-open/run:rotate-90" />
        {open ? 'Hide results' : 'Show results'}
      </summary>
      {open && <div className="border-t border-border/60">{children}</div>}
    </details>
  )
}

function ContextBody({
  taskId,
  context,
  outcome,
  order,
}: {
  taskId: string
  context: VerificationMetadata
  outcome: Outcome
  order?: WorkOrder
}) {
  // Checkpoint grounds link into the assertion table, so the banner and the
  // table read one attempt list that pages on until every ground's attempt
  // row is loaded.
  const attempts = useVerificationPages(taskId, context.id, 'attempts', groundPageLimit)
  const assertions = useWholeCollection(taskId, context.id, 'assertions')
  const selections = useWholeCollection(taskId, context.id, 'selections')
  const publications = useWholeCollection(taskId, context.id, 'publications')
  const attemptList = items(attempts)
  const reference =
    order?.checkpoint?.verification?.context_id === context.id ? order.checkpoint.verification : undefined
  const groundAttempts =
    outcome !== 'needs_operator'
      ? []
      : reference && reference.grounds.length > 0
        ? reference.grounds.flatMap((ground) => (ground.attempt_id ? [ground.attempt_id] : []))
        : sealedAttemptGroundIds(context)
  const groundSearch = useGroundAttemptPages(attempts, groundAttempts)
  const attemptByRun = new Map<string, VerificationMetadata>()
  for (const attempt of attemptList) {
    attemptByRun.set(attempt.id, attempt)
    if (attempt.run_id) attemptByRun.set(attempt.run_id, attempt)
  }
  const assertionList = assertions.items
  const passed = assertionList.filter((assertion) => assertion.metadata.outcome === 'pass').length
  const kits = selections.items
  const eligible = kits.filter((kit) => kit.metadata.eligibility === 'eligible')
  const drifted = kits.flatMap((kit) =>
    pinDriftWarnings(kit.metadata.reasons).map((drift, index) => ({ key: `${kit.id}:${index}`, kit, drift })),
  )
  const publicationList = publications.items
  const publication =
    publicationList.find((entry) => entry.metadata.current === 'true') ??
    [...publicationList].sort((a, b) => Number(b.metadata.generation ?? 0) - Number(a.metadata.generation ?? 0))[0]
  const earlierPublications = publications.complete
    ? publicationList.filter((entry) => entry.id !== publication?.id).length
    : 0
  const running = attemptList.filter((attempt) => ['running', 'pending'].includes(attempt.state))
  const note = context.metadata.reason?.trim() || context.metadata.required_action?.trim()

  return (
    <>
      <ResultBanner
        taskId={taskId}
        context={context}
        outcome={outcome}
        passed={passed}
        total={assertions.complete ? assertionList.length : 0}
        reference={reference}
        attempts={attempts}
        groundSearch={groundSearch}
      />
      <div className="divide-y divide-border/60">
        {eligible.length > 0 && (
          <Row label="Kits">
            <span className="flex flex-wrap gap-1.5">
              {eligible.map((kit) => (
                <Badge key={kit.id} variant="mono" title={kit.metadata.digest}>
                  {kit.metadata.kit_id}
                </Badge>
              ))}
              {selections.complete && kits.length > eligible.length && (
                <span className="text-xs text-muted">
                  {kits.length - eligible.length} not eligible for this revision
                </span>
              )}
            </span>
          </Row>
        )}
        {drifted.length > 0 && (
          <Row label="Pin drift">
            <ul className="space-y-1" aria-label="Kit pin drift">
              {drifted.map(({ key, kit, drift }) => (
                <li key={key} className="flex min-w-0 flex-wrap items-center gap-1.5 text-sm">
                  <Badge variant="mono" title={kit.metadata.digest}>
                    {kit.metadata.kit_id}
                  </Badge>
                  <span className="min-w-0 break-words">{drift.text}</span>
                </li>
              ))}
            </ul>
            <p className="mt-1 text-xs text-muted">
              A kit pinned to an older document version stays eligible. The drift is a warning.
            </p>
          </Row>
        )}
        <CaptureGallery taskId={taskId} contextId={context.id} attemptByRun={attemptByRun} />
        {(assertionList.length > 0 || attemptList.length > 0 || assertions.error) && (
          <Row label="Assertions">
            {assertions.error ? (
              <ReadFailure what="The assertions" error={assertions.error} onRetry={assertions.retry} />
            ) : !assertions.complete || attempts.isPending ? (
              <span className="text-xs text-muted">Loading…</span>
            ) : (
              <AssertionTable
                taskId={taskId}
                contextId={context.id}
                assertions={assertionList}
                attemptByRun={attemptByRun}
                attempts={attemptList}
              />
            )}
          </Row>
        )}
        {publication && (
          <Row label="Pull request">
            <PublicationLine publication={publication} earlier={earlierPublications} />
          </Row>
        )}
        {running.map((attempt) => (
          <Row key={attempt.id} label="In progress">
            <div className="space-y-2">
              <span className="text-sm">
                {exerciseName(attempt) ?? attempt.metadata.kit_id ?? 'Attempt'} running ·{' '}
                {duration(attempt.metadata.started_at ?? attempt.at)}
              </span>
              <VerificationObservationForm taskId={taskId} contextId={context.id} runId={attempt.id} />
            </div>
          </Row>
        ))}
      </div>
      {note && outcome !== 'needs_operator' && (
        <Fold summary="Verifier's report">
          <p className="whitespace-pre-wrap break-words text-sm leading-6 text-foreground/85">{note}</p>
        </Fold>
      )}
      <Fold summary="Details">
        <dl className="mb-3 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
          <dt className="text-muted">Context</dt>
          <dd className="break-all font-mono">{context.id}</dd>
          <dt className="text-muted">Head</dt>
          <dd className="break-all font-mono">{context.metadata.source_sha}</dd>
          {context.metadata.baseline_sha && (
            <>
              <dt className="text-muted">Baseline</dt>
              <dd className="break-all font-mono">{context.metadata.baseline_sha}</dd>
            </>
          )}
          {context.metadata.deciding_actor && (
            <>
              <dt className="text-muted">Sealed by</dt>
              <dd className="break-all">{context.metadata.deciding_actor}</dd>
            </>
          )}
          {context.metadata.disposition && (
            <>
              <dt className="text-muted">Disposition</dt>
              <dd>{context.metadata.disposition.replaceAll('_', ' ')}</dd>
            </>
          )}
          <dt className="text-muted">Attempts</dt>
          <dd>{context.metadata.attempt_count ?? attemptList.length}</dd>
        </dl>
        <div className="divide-y divide-border/60 rounded border border-border">
          {(
            [
              ['attempts', 'Attempts'],
              ['evidence', 'Evidence'],
              ['obligations', 'Ordinary obligations'],
              ['operations', 'External operations'],
              ['publications', `Publication history${earlierPublications ? ` (${earlierPublications + 1})` : ''}`],
              ['selections', 'Kit selection'],
            ] as Array<[VerificationCollection, string]>
          ).map(([kind, label]) => (
            <CollectionFold key={kind} taskId={taskId} contextId={context.id} kind={kind} label={label} />
          ))}
        </div>
      </Fold>
    </>
  )
}

function ReadFailure({ what, error, onRetry }: { what: string; error: Error; onRetry: () => void }) {
  return (
    <div role="alert" className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-sm text-attention">
      <span className="flex min-w-0 items-start gap-2">
        <AlertTriangle className="mt-0.5 size-4 shrink-0" />
        <span className="min-w-0 break-words">
          {what} could not be loaded: {error.message}
        </span>
      </span>
      <Button variant="outline" size="sm" onClick={onRetry}>
        Retry
      </Button>
    </div>
  )
}

function ResultBanner({
  taskId,
  context,
  outcome,
  passed,
  total,
  reference,
  attempts,
  groundSearch,
}: {
  taskId: string
  context: VerificationMetadata
  outcome: Outcome
  passed: number
  total: number
  reference?: WorkOrderVerificationCheckpoint
  attempts: VerificationPages
  groundSearch: GroundAttemptSearch
}) {
  if (outcome === 'running' || outcome === 'queued' || outcome === 'pending') return null
  const head = short(context.metadata.source_sha)
  const tally = total > 0 ? `${passed} of ${total} assertions passed` : undefined
  if (outcome === 'needs_operator') {
    // Grounds come from the work-order reference when it names this context.
    // A historical context links the attempt grounds its sealed record names,
    // and the sealed summary names unstarted subjects and their permissions.
    const groundsSummary = context.metadata.checkpoint_grounds?.trim()
    const sealedAttempts = sealedAttemptGroundIds(context)
    const checkpointHead = context.metadata.checkpoint_head || context.metadata.source_sha
    return (
      <div className="flex items-start gap-2 border-b border-border bg-attention-soft px-4 py-2.5 text-sm text-attention">
        <AlertTriangle className="mt-0.5 size-4 shrink-0" />
        <div className="min-w-0 space-y-1">
          <p className="font-medium">Verification checkpoint — waiting on you</p>
          {context.metadata.reason && (
            <p className="whitespace-pre-wrap break-words font-normal text-foreground/85">{context.metadata.reason}</p>
          )}
          {context.metadata.required_action && (
            <p className="whitespace-pre-wrap break-words font-normal text-foreground">
              <span className="font-medium">Required action: </span>
              {context.metadata.required_action}
            </p>
          )}
          {reference && reference.grounds.length > 0 ? (
            <>
              <VerificationCheckpointGrounds
                taskId={taskId}
                contextId={context.id}
                grounds={reference.grounds}
                unloadedAttempts={groundSearch.searching ? undefined : groundSearch.unloaded}
              />
              <UnloadedGrounds search={groundSearch} />
            </>
          ) : (
            <>
              {sealedAttempts.length > 0 && (
                <RecordedAttemptGrounds
                  taskId={taskId}
                  contextId={context.id}
                  attemptIds={sealedAttempts}
                  attempts={attempts}
                  search={groundSearch}
                />
              )}
              {groundsSummary && <p className="text-xs font-normal text-foreground/85">Grounds: {groundsSummary}</p>}
            </>
          )}
          {checkpointHead && (
            <p className="font-mono text-[11px] font-normal text-muted">
              at {short(checkpointHead)}
              {context.metadata.checkpoint_attempt && ` · released by ${context.metadata.checkpoint_attempt}`}
            </p>
          )}
        </div>
      </div>
    )
  }
  const ok = outcome === 'passed'
  return (
    <div
      className={cn(
        'flex flex-wrap items-center gap-x-2 gap-y-1 border-b border-border px-4 py-2.5 text-sm font-medium',
        ok ? 'bg-positive-soft text-positive' : 'bg-failure-soft/60 text-failure',
      )}
    >
      {ok ? <Check className="size-4 shrink-0" /> : <X className="size-4 shrink-0" />}
      {ok ? 'Verification passed' : 'Verification failed'}
      {head && <span className="font-mono text-xs font-normal opacity-80">at {head}</span>}
      {tally && <span className="text-xs font-normal opacity-80">· {tally}</span>}
    </div>
  )
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="grid grid-cols-1 gap-x-3 gap-y-1 px-4 py-2.5 sm:grid-cols-[6.5rem_1fr]">
      <span className="pt-0.5 text-xs text-muted">{label}</span>
      <div className="min-w-0">{children}</div>
    </div>
  )
}

// Screenshots the kit retained, one strip above the assertions so the
// browser evidence is the first thing an operator sees. The list projection
// names the type; the capture itself is read per thumbnail, on demand.
const galleryPageLimit = 50
const galleryPageCap = 4

function CaptureGallery({
  taskId,
  contextId,
  attemptByRun,
}: {
  taskId: string
  contextId: string
  attemptByRun: Map<string, VerificationMetadata>
}) {
  const evidence = useVerificationPages(taskId, contextId, 'evidence', galleryPageLimit)
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = evidence
  const pages = evidence.data?.pages.length ?? 0
  useEffect(() => {
    if (hasNextPage && !isFetchingNextPage && pages < galleryPageCap) void fetchNextPage()
  }, [hasNextPage, isFetchingNextPage, pages, fetchNextPage])
  const captures = items(evidence)
    .filter((entry) => entry.metadata.type === 'visual_capture')
    .sort((a, b) => (a.metadata.captured_at || a.at).localeCompare(b.metadata.captured_at || b.at))
  if (captures.length === 0) return null
  // One exercise capturing several times is the common case; naming it on
  // every tile says nothing, so the caption falls back to the capture time.
  const exercises = new Set(captures.map((capture) => exerciseName(attemptByRun.get(capture.run_id)) ?? ''))
  return (
    <Row label="Screenshots">
      <ul className="flex flex-wrap gap-2" aria-label="Retained screenshots">
        {captures.map((capture) => (
          <li key={capture.id}>
            <CaptureThumb
              taskId={taskId}
              contextId={contextId}
              capture={capture}
              exercise={exercises.size > 1 ? exerciseName(attemptByRun.get(capture.run_id)) : undefined}
            />
          </li>
        ))}
        {hasNextPage && pages >= galleryPageCap && (
          <li className="self-center text-[11px] text-faint">More captures under Details.</li>
        )}
      </ul>
    </Row>
  )
}

function clockTime(value: string) {
  const at = new Date(value)
  if (!Number.isFinite(at.getTime())) return ''
  return at.toLocaleTimeString('en', { hour: '2-digit', minute: '2-digit', second: '2-digit' })
}

function captureTarget(evidence: VerificationEvidence | undefined) {
  const payload = evidence?.Envelope.payload as { target?: string } | null | undefined
  return payload?.target?.trim() || undefined
}

function CaptureThumb({
  taskId,
  contextId,
  capture,
  exercise,
}: {
  taskId: string
  contextId: string
  capture: VerificationMetadata
  exercise?: string
}) {
  const query = useVerificationEvidence(taskId, contextId, capture.id)
  const artifact = imageArtifactOf(query.data)
  const target = captureTarget(query.data)
  const capturedAt = capture.metadata.captured_at || capture.at
  const caption = [exercise, clockTime(capturedAt)].filter(Boolean).join(' · ') || capture.id
  const detail = [caption, target].filter(Boolean).join(' · ')
  const dialog = useRef<HTMLDialogElement>(null)
  const [lightbox, setLightbox] = useState(false)
  if (query.error)
    return (
      <p role="alert" className="text-xs text-attention">
        {query.error.message}
      </p>
    )
  if (!artifact)
    return (
      <span
        role="status"
        aria-label="Loading capture"
        className="block h-24 w-36 animate-pulse rounded border border-border bg-surface"
      />
    )
  return (
    <>
      <button
        type="button"
        onClick={() => {
          setLightbox(true)
          dialog.current?.showModal()
        }}
        className="group block w-36 overflow-hidden rounded border border-border bg-surface text-left hover:border-edge"
        title={detail}
      >
        <EvidenceImage
          taskId={taskId}
          contextId={contextId}
          evidenceId={capture.id}
          artifactId={artifact.artifact_id}
          mediaType={artifact.media_type}
          alt={detail}
          className="h-24 w-36 object-cover object-top"
        />
        <span className="block truncate px-1.5 py-1 text-[11px] text-muted group-hover:text-foreground">{caption}</span>
      </button>
      <dialog
        ref={dialog}
        onClose={() => setLightbox(false)}
        className="m-auto max-h-[92vh] max-w-[92vw] rounded-lg border border-border bg-background p-0 text-foreground backdrop:bg-black/70"
      >
        <div className="flex items-center gap-3 border-b border-border px-4 py-2 text-sm">
          <span className="min-w-0 flex-1 truncate" title={detail}>
            {detail}
          </span>
          <button
            type="button"
            className="text-xs text-muted hover:text-foreground"
            onClick={() => dialog.current?.close()}
          >
            Close
          </button>
        </div>
        <div className="max-h-[80vh] overflow-auto p-2">
          {lightbox && (
            <EvidenceImage
              taskId={taskId}
              contextId={contextId}
              evidenceId={capture.id}
              artifactId={artifact.artifact_id}
              mediaType={artifact.media_type}
              alt={detail}
              className="max-h-[78vh]"
            />
          )}
        </div>
      </dialog>
    </>
  )
}

// Bounds the pages read to resolve sealed attempt grounds and their evidence.
const groundPageLimit = 50
const groundPageCap = 20

type VerificationPages = ReturnType<typeof useVerificationPages>
type GroundAttemptSearch = { searching: boolean; unloaded: string[] }

// A ground's attempt may sit beyond the first page; read on until every
// named attempt resolves, so its row (the link target) is rendered and no
// other attempt stands in for it.
function useGroundAttemptPages(attempts: VerificationPages, attemptIds: string[]): GroundAttemptSearch {
  const attemptList = items(attempts)
  const unloaded = attemptIds.filter((id) => !attemptList.some((attempt) => attempt.id === id))
  const pending = unloaded.length > 0
  const pages = attempts.data?.pages.length ?? 0
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = attempts
  useEffect(() => {
    if (pending && hasNextPage && !isFetchingNextPage && pages < groundPageCap) void fetchNextPage()
  }, [pending, hasNextPage, isFetchingNextPage, pages, fetchNextPage])
  const searching = attempts.isPending || (pending && Boolean(hasNextPage) && pages < groundPageCap)
  return { searching, unloaded }
}

function UnloadedGrounds({ search }: { search: GroundAttemptSearch }) {
  if (search.searching || search.unloaded.length === 0) return null
  return (
    <p className="text-xs font-normal text-foreground/85">
      Sealed attempt grounds outside the loaded attempt pages:{' '}
      <span className="font-mono">{search.unloaded.join(', ')}</span>
    </p>
  )
}

function RecordedAttemptGrounds({
  taskId,
  contextId,
  attemptIds,
  attempts,
  search,
}: {
  taskId: string
  contextId: string
  attemptIds: string[]
  attempts: VerificationPages
  search: GroundAttemptSearch
}) {
  const evidence = useVerificationPages(taskId, contextId, 'evidence', groundPageLimit)
  const evidencePages = evidence.data?.pages.length ?? 0
  const { hasNextPage: moreEvidence, isFetchingNextPage: fetchingEvidence, fetchNextPage: nextEvidence } = evidence
  useEffect(() => {
    if (moreEvidence && !fetchingEvidence && evidencePages < groundPageCap) void nextEvidence()
  }, [moreEvidence, fetchingEvidence, evidencePages, nextEvidence])
  if (attempts.isPending) return null
  const { grounds } = sealedAttemptGrounds(
    attemptIds,
    items(attempts),
    items(evidence),
    !evidence.isPending && !moreEvidence,
  )
  return (
    <>
      {grounds.length > 0 && <VerificationCheckpointGrounds taskId={taskId} contextId={contextId} grounds={grounds} />}
      <UnloadedGrounds search={search} />
    </>
  )
}

function AssertionTable({
  taskId,
  contextId,
  assertions,
  attemptByRun,
  attempts,
}: {
  taskId: string
  contextId: string
  assertions: VerificationMetadata[]
  attemptByRun: Map<string, VerificationMetadata>
  attempts: VerificationMetadata[]
}) {
  // Exercises that produced no assertion (an attempt that failed before
  // asserting, or is still running) still get a row so the table reads as
  // "what the kit ran", not just "what passed".
  const covered = new Set(assertions.map((assertion) => assertion.run_id))
  const silent = attempts.filter(
    (attempt) => !covered.has(attempt.id) && !covered.has(attempt.run_id) && attempt.state !== 'running',
  )
  const rows = [...assertions].sort((a, b) =>
    (exerciseName(attemptByRun.get(a.run_id)) ?? '').localeCompare(exerciseName(attemptByRun.get(b.run_id)) ?? ''),
  )
  // Checkpoint grounds link here: each attempt's first row carries its anchor.
  const anchored = new Set<string>()
  const anchorFor = (runId: string) => {
    if (!runId || anchored.has(runId)) return undefined
    anchored.add(runId)
    return verificationAttemptAnchor(contextId, runId)
  }
  return (
    <ul className="divide-y divide-border/60 text-sm">
      {rows.map((assertion) => (
        <AssertionRow
          key={assertion.id}
          taskId={taskId}
          contextId={contextId}
          assertion={assertion}
          exercise={exerciseName(attemptByRun.get(assertion.run_id))}
          anchor={anchorFor(assertion.run_id)}
        />
      ))}
      {silent.map((attempt) => (
        <li
          key={attempt.id}
          id={anchorFor(attempt.id)}
          className="flex flex-wrap items-center gap-x-3 gap-y-1 py-1.5 text-muted"
        >
          <span
            className={cn(
              'inline-flex size-4 shrink-0 items-center justify-center rounded-full',
              attempt.state === 'failed' ? 'bg-failure-soft text-failure' : 'border border-edge',
            )}
          >
            {attempt.state === 'failed' ? <X className="size-3" /> : null}
          </span>
          <span className="min-w-0 flex-1 break-words">
            {exerciseName(attempt) ?? attempt.id}
            <span>
              {' '}
              · no assertions recorded
              {attempt.state === 'failed'
                ? ', attempt failed'
                : attemptStateNotes[attempt.metadata.outcome ?? attempt.state]
                  ? `, attempt ${attemptStateNotes[attempt.metadata.outcome ?? attempt.state]}`
                  : ''}
            </span>
          </span>
        </li>
      ))}
    </ul>
  )
}

const attemptStateNotes: Record<string, string> = {
  blocked: 'blocked',
  waiting: 'waiting on an operator',
  timed_out: 'timed out',
  cancelled: 'cancelled',
}

function AssertionRow({
  taskId,
  contextId,
  assertion,
  exercise,
  anchor,
}: {
  taskId: string
  contextId: string
  assertion: VerificationMetadata
  exercise?: string
  anchor?: string
}) {
  const [open, setOpen] = useState(false)
  const pass = assertion.metadata.outcome === 'pass'
  const evidenceId = assertion.metadata.evidence_id || assertion.id
  return (
    <li id={anchor} className="py-1.5 first:pt-0 last:pb-0">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <span
          className={cn(
            'inline-flex size-4 shrink-0 items-center justify-center rounded-full',
            pass ? 'bg-positive-soft text-positive' : 'bg-failure-soft text-failure',
          )}
        >
          {pass ? <Check className="size-3" /> : <X className="size-3" />}
          <span className="sr-only">{pass ? 'Passed' : 'Failed'}</span>
        </span>
        <span className="min-w-0 flex-1 break-words">
          {exercise ? <span className="font-medium">{exercise}</span> : <span className="text-muted">Unnamed run</span>}
          <span className="text-muted"> · {assertion.metadata.assertion_id}</span>
        </span>
        {assertion.metadata.required !== 'true' && <span className="text-[11px] text-faint">optional</span>}
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen(!open)}
          className="ml-auto text-xs text-primary hover:underline"
          title={evidenceId}
        >
          {open ? 'Hide evidence' : 'Show evidence'}
        </button>
      </div>
      {open && <AssertionEvidence taskId={taskId} contextId={contextId} evidenceId={evidenceId} />}
    </li>
  )
}

type AssertionPayload = {
  text?: string
  expected?: string
  actual?: string
  supporting?: Array<{ evidence_id?: string }>
}

// What the assertion checked and what it was judged on: the captures and
// observations it cites render in place, with the raw record behind a fold.
function AssertionEvidence({
  taskId,
  contextId,
  evidenceId,
}: {
  taskId: string
  contextId: string
  evidenceId: string
}) {
  const query = useVerificationEvidence(taskId, contextId, evidenceId)
  if (query.isPending)
    return (
      <p role="status" className="mt-2 text-xs text-muted">
        Loading evidence…
      </p>
    )
  if (query.error)
    return (
      <p role="alert" className="mt-2 text-xs text-attention">
        Evidence could not be loaded: {query.error.message}
      </p>
    )
  const envelope = query.data.Envelope
  const payload = (envelope.payload ?? {}) as AssertionPayload
  const supporting = (payload.supporting ?? []).map((ref) => ref.evidence_id).filter((id): id is string => Boolean(id))
  return (
    <div className="mt-2 space-y-2 rounded border border-border bg-background p-3 text-xs">
      {envelope.type === 'assertion_result' ? (
        <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
          {payload.text && (
            <>
              <dt className="text-muted">Checked</dt>
              <dd className="whitespace-pre-wrap break-words">{payload.text}</dd>
            </>
          )}
          {payload.expected && (
            <>
              <dt className="text-muted">Expected</dt>
              <dd className="whitespace-pre-wrap break-words">{payload.expected}</dd>
            </>
          )}
          {payload.actual && (
            <>
              <dt className="text-muted">Actual</dt>
              <dd className="whitespace-pre-wrap break-all font-mono">{prettyValue(payload.actual)}</dd>
            </>
          )}
        </dl>
      ) : (
        <RawPayload envelope={query.data} />
      )}
      {supporting.length > 0 && (
        <div className="space-y-2 border-t border-border pt-2">
          <p className="text-xs text-muted">Judged on</p>
          {supporting.map((id) => (
            <SupportingEvidence key={id} taskId={taskId} contextId={contextId} evidenceId={id} />
          ))}
        </div>
      )}
      {envelope.type === 'assertion_result' && (
        <details className="group">
          <summary className="cursor-pointer select-none text-muted hover:text-foreground [&::-webkit-details-marker]:hidden">
            Raw record
          </summary>
          <RawPayload envelope={query.data} />
        </details>
      )}
    </div>
  )
}

// A JSON-encoded string reads better re-indented; anything else stays as is.
function prettyValue(value: string) {
  try {
    const parsed = JSON.parse(value)
    if (parsed && typeof parsed === 'object') return JSON.stringify(parsed, null, 2)
  } catch {
    // not JSON
  }
  return value
}

function RawPayload({ envelope }: { envelope: VerificationEvidence }) {
  return (
    <section aria-label="Structured evidence" className="mt-1">
      <p className="mb-1 break-all text-muted">
        {envelope.Envelope.type} · {envelope.Envelope.id} · captured by {envelope.Envelope.captured_by.identity}
      </p>
      <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-all rounded bg-surface p-2">
        {JSON.stringify(envelope.Envelope.payload, null, 2)}
      </pre>
    </section>
  )
}

function SupportingEvidence({
  taskId,
  contextId,
  evidenceId,
}: {
  taskId: string
  contextId: string
  evidenceId: string
}) {
  const query = useVerificationEvidence(taskId, contextId, evidenceId)
  if (query.isPending)
    return (
      <p role="status" className="text-muted">
        Loading {evidenceId}…
      </p>
    )
  if (query.error)
    return (
      <p role="alert" className="text-attention">
        {evidenceId}: {query.error.message}
      </p>
    )
  const envelope = query.data.Envelope
  const image = imageArtifactOf(query.data)
  if (envelope.type === 'visual_capture' && image) {
    const caption = captureTarget(query.data) ?? 'Screenshot'
    return (
      <figure className="space-y-1">
        <EvidenceImage
          taskId={taskId}
          contextId={contextId}
          evidenceId={evidenceId}
          artifactId={image.artifact_id}
          mediaType={image.media_type}
          alt={caption}
          className="max-h-96 rounded border border-border"
        />
        <figcaption className="text-muted">
          {caption} · {envelope.captured_at}
        </figcaption>
      </figure>
    )
  }
  if (envelope.type === 'state_observation') {
    const payload = envelope.payload as { target?: string; method?: string; value?: unknown }
    return (
      <div>
        <p className="text-muted">
          Observed {payload.target ?? 'state'}
          {payload.method ? ` via ${payload.method}` : ''}
        </p>
        {payload.value !== undefined && (
          <pre className="mt-1 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded bg-surface p-2">
            {typeof payload.value === 'string' ? prettyValue(payload.value) : JSON.stringify(payload.value, null, 2)}
          </pre>
        )}
      </div>
    )
  }
  return <RawPayload envelope={query.data} />
}

const deliveryBadge: Record<string, 'positive' | 'attention' | 'failure' | 'default'> = {
  published: 'positive',
  pending: 'default',
  failed: 'failure',
  superseded: 'default',
}

function PublicationLine({ publication, earlier }: { publication: VerificationMetadata; earlier: number }) {
  const state = publication.metadata.delivery_state || publication.state
  const variant = deliveryBadge[state] ?? 'attention'
  const drift =
    publication.metadata.observed_head &&
    publication.metadata.target_head &&
    publication.metadata.observed_head !== publication.metadata.target_head
  return (
    <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
      <Badge variant={variant}>{state === 'published' ? 'Body published' : state.replaceAll('_', ' ')}</Badge>
      {publication.metadata.generation && (
        <span className="text-xs text-muted">generation {publication.metadata.generation}</span>
      )}
      {publication.metadata.head_sha && (
        <span className="font-mono text-xs text-muted" title={publication.metadata.head_sha}>
          head {short(publication.metadata.head_sha)}
        </span>
      )}
      {drift && (
        <span className="inline-flex items-center gap-1 text-xs text-attention">
          <AlertTriangle className="size-3" /> observed head differs from target
        </span>
      )}
      {publication.metadata.last_attempt_at && (
        <span className="text-[11px] text-faint">{absoluteTime(publication.metadata.last_attempt_at)}</span>
      )}
      {earlier > 0 && (
        <span className="text-[11px] text-faint">
          · {earlier} earlier generation{earlier === 1 ? '' : 's'}
        </span>
      )}
    </div>
  )
}

function Fold({ summary, children }: { summary: string; children: ReactNode }) {
  const [open, setOpen] = useState(false)
  return (
    <details
      className="group border-t border-border"
      open={open}
      onToggle={(event) => setOpen((event.target as HTMLDetailsElement).open)}
    >
      <summary className="flex cursor-pointer list-none select-none items-center gap-1.5 px-4 py-2 text-xs text-muted hover:text-foreground [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" />
        {summary}
      </summary>
      <div className="px-4 pb-3">{open && children}</div>
    </details>
  )
}

function CollectionFold({
  taskId,
  contextId,
  kind,
  label,
}: {
  taskId: string
  contextId: string
  kind: VerificationCollection
  label: string
}) {
  const [open, setOpen] = useState(false)
  return (
    <details open={open} onToggle={(event) => setOpen((event.target as HTMLDetailsElement).open)} className="group">
      <summary className="flex cursor-pointer list-none select-none items-center gap-1.5 px-3 py-1.5 text-xs hover:bg-surface [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 text-muted transition-transform group-open:rotate-90" />
        {label}
      </summary>
      {open && (
        <div className="px-3 pb-3">
          <CollectionPages taskId={taskId} contextId={contextId} kind={kind} label={label} />
        </div>
      )}
    </details>
  )
}

// The merge gate needs one line, not a second rendering of the table: the
// verdict at the head under decision, with a jump to the entry that has the
// rest.
export function VerificationVerdictLine({ item }: { item: ActivityItem }) {
  // Tasks without a verify stage never query the verification summary.
  if (
    !item.task.policy_contract?.verify_stage &&
    !(item.work_orders ?? []).some((order) => order.stage === 'verify') &&
    item.task.next_stage !== 'verify'
  )
    return null
  return <VerdictLine item={item} />
}

function VerdictLine({ item }: { item: ActivityItem }) {
  const summary = useTaskVerification(item.task.id)
  const first = summary.data?.pages[0]
  const contexts = summary.data?.pages.flatMap((page) => page.contexts?.items ?? []) ?? []
  const current = contexts.find((context) => context.id === first?.current_context_id)
  const assertions = useWholeCollection(item.task.id, current?.id ?? '', 'assertions')
  if (summary.isPending)
    return (
      <p role="status" className="py-2 text-sm text-muted">
        Loading verification…
      </p>
    )
  if (!current && summary.error)
    return (
      <div className="py-2">
        <ReadFailure what="The verification" error={summary.error} onRetry={() => void summary.refetch()} />
      </div>
    )
  if (!current)
    return (
      <p className="flex items-center gap-2 py-2 text-sm text-muted">
        <AlertTriangle className="size-4 text-attention" /> No sealed verification at the head under review.
      </p>
    )
  const list = assertions.items
  const passed = list.filter((assertion) => assertion.metadata.outcome === 'pass').length
  const outcome = current.metadata.outcome
  const ok = outcome === 'succeeded'
  const line = (
    <p
      className={cn(
        'flex flex-wrap items-center gap-x-2 gap-y-1 py-2 text-sm',
        ok ? 'text-positive' : 'text-attention',
      )}
    >
      {ok ? <Check className="size-4" /> : <AlertTriangle className="size-4" />}
      <span className="font-medium">
        {ok ? 'Verification passed' : `Verification ${outcome?.replaceAll('_', ' ')}`}
      </span>
      <span className="font-mono text-xs text-muted">at {short(current.metadata.source_sha)}</span>
      {assertions.complete && list.length > 0 && (
        <span className="text-xs text-muted">
          · {passed} of {list.length} assertions
        </span>
      )}
      {!assertions.complete && !assertions.error && <span className="text-xs text-muted">· Loading…</span>}
      <a href={`#verification-${current.id}`} className="text-xs text-primary hover:underline">
        See the run
      </a>
    </p>
  )
  if (!assertions.error && !summary.error) return line
  return (
    <div>
      {line}
      {assertions.error && <ReadFailure what="The assertions" error={assertions.error} onRetry={assertions.retry} />}
      {/* The first page already named this verdict, so only the runs before it
          are missing, and the text says no more than that. */}
      {summary.error && (
        <div className={cn(assertions.error && 'pt-2')}>
          <ReadFailure
            what="The earlier verification runs"
            error={summary.error}
            onRetry={() => void summary.refetch()}
          />
        </div>
      )}
    </div>
  )
}
