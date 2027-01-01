import { Link } from '@tanstack/react-router'

import { buildTimeline, type TimelineEntry } from '../../lib/activity'
import type { ActivityItem, SpecVersion } from '../../lib/types'
import { absoluteTime, relativeTime } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { decisionHeadline } from '../decisions/decision-model'
import { CheckpointProposalDiff } from '../task/checkpoint-proposal-diff'
import { CheckStatusList } from '../task/next-action-checks'
import { MergeGateReviewCard } from '../task/review-panel'
import { SpecCard } from '../task/spec-card'
import { useTaskDetail } from '../task/use-task-detail'
import { VerificationEntry } from '../task/verification-entry'
import { citedDecisionsOf, citedDocumentsOf, documentName } from '../task/work-order-recovery-card'
import { ErrorState } from '../ui/error-state'
import { MarkdownProse } from '../ui/markdown-prose'
import { Skeleton } from '../ui/skeleton'
import { KitChangeImpact } from './kit-change'
import { planFiles, splitPlanSections } from './plan-sections'
import { useNextAction } from './use-next-actions'

type JobEntry = Extract<TimelineEntry, { type: 'job' }>

const planKinds = new Set(['plan_approval', 'plan_revision'])

// The context a decision needs, rendered in the selected decision's detail
// view without leaving the Inbox (req-operator-next-action AC-2.3, AC-2.8).
// The section is chosen by the server's next-action kind; each one is the
// task-detail component that already renders that context. The task read has
// its own loading and error-with-retry state, and the detail view is keyed by
// workspace and item, so a late read never shows under another selection.
export function DecisionContext({ taskId, kind }: { taskId: string; kind: string }) {
  return kind === 'kit_change' ? <KitChangeContext taskId={taskId} /> : <TaskContext taskId={taskId} kind={kind} />
}

function TaskContext({ taskId, kind }: { taskId: string; kind: string }) {
  const { data: item, error, refetch, isFetching } = useTaskDetail(taskId)
  return (
    <section aria-label="Decision context" data-decision-context={kind} aria-busy={!item && error == null}>
      {!item && error == null && <Skeleton className="h-32" />}
      {error != null && (
        <ErrorState
          className="py-8"
          title="Could not load this task"
          error={error}
          onRetry={() => void refetch()}
          retrying={isFetching}
        />
      )}
      {item && <ContextSection item={item} kind={kind} />}
    </section>
  )
}

// The inbox item carries the compact next action, so the checks come from the
// same full statement the task page reads.
function CheckHoldContext({ item }: { item: ActivityItem }) {
  const { data: action } = useNextAction(item.task.id)
  return <CheckStatusList action={action} />
}

// The change to approved checks comes from the full statement alone. It does
// not wait for the task read, because its choices do not either, and a person
// must see the change whenever they can decide on it.
function KitChangeContext({ taskId }: { taskId: string }) {
  // The task read also follows the task's stream, which brings in a change that
  // another commit makes while this decision stays open.
  useTaskDetail(taskId)
  const { data: action } = useNextAction(taskId)
  return (
    <section aria-label="Decision context" data-decision-context="kit_change" aria-busy={!action}>
      {action ? <KitChangeImpact taskId={taskId} action={action} /> : <Skeleton className="h-24" />}
    </section>
  )
}

function ContextSection({ item, kind }: { item: ActivityItem; kind: string }) {
  if (planKinds.has(kind))
    return item.spec ? (
      <PlanContext item={item} spec={item.spec} />
    ) : (
      <p className="text-sm text-muted">No plan has been submitted.</p>
    )
  if (kind === 'agent_question') return <CheckpointContext item={item} />
  if (kind === 'check_hold') return <CheckHoldContext item={item} />

  if (kind === 'parked') return <ParkReason item={item} />
  if (kind === 'dispatch_exhausted') return <DispatchFailure item={item} />
  if (kind === 'merge_approval' || kind === 'merge_execution') return <MergeGateReviewCard item={item} />
  // Newest first, so `find` reads the latest run of a stage.
  const jobs = buildTimeline(item)
    .filter((entry): entry is JobEntry => entry.type === 'job')
    .reverse()
  if (kind === 'review_bounce_limit' && item.summaries?.invalid_output_limit) {
    // A stage other than review reached the limit with invalid output, so no
    // reviewer feedback decided it: show that stage's last validation error
    // (req-operator-next-action AC-2.3).
    const limit = item.summaries.invalid_output_limit
    return (
      <section aria-label="Invalid output" className="rounded-lg border border-border px-3 py-3">
        <h4 className="text-xs font-medium text-muted">Last validation error</h4>
        <p className="mt-1 whitespace-pre-wrap break-words text-sm">
          {limit.error || 'The stage recorded no validation error.'}
        </p>
      </section>
    )
  }
  if (kind === 'review_bounce_limit') {
    // Newest first. Seated reviews live in panel entries and older single
    // reviews in job entries, so the latest review is whichever comes first.
    const entries = buildTimeline(item).reverse()
    const reviewIndex = entries.findIndex(
      (entry) => entry.type === 'panel' || (entry.type === 'job' && entry.job.stage === 'review'),
    )
    const review = entries[reviewIndex]
    const reply = entries
      .slice(0, Math.max(reviewIndex, 0))
      .find((entry): entry is JobEntry => entry.type === 'job' && entry.job.stage === 'implement')
    if (review) {
      return (
        <div className="space-y-3">
          <section aria-label="Latest reviewer feedback" className="rounded-lg border border-border px-3 py-3">
            <h3 className="sr-only">Latest reviewer feedback</h3>
            {review.type === 'panel' ? (
              <PanelFeedback panel={review} />
            ) : (
              review.type === 'job' && <ContextProse>{review.summary}</ContextProse>
            )}
          </section>
          {reply && (
            <section aria-label="Implementer reply" className="rounded-lg border border-border px-3 py-3">
              <h3 className="text-xs font-medium text-muted">Implementer reply</h3>
              <ContextProse className="mt-1">{reply.summary}</ContextProse>
            </section>
          )}
        </div>
      )
    }
  }
  if (kind === 'verification_disposition') {
    const verify = jobs.find((entry) => entry.job.stage === 'verify' && entry.job.started_at)
    return verify ? (
      <ol>
        <VerificationEntry item={item} job={verify.job} order={verify.order} />
      </ol>
    ) : (
      <p className="text-sm text-muted">No verification has run yet.</p>
    )
  }
  if (item.stalled?.unsatisfiable_edge) {
    const blockers = (item.stalled.blocking_task_ids ?? item.task.blocking_task_ids ?? []).map(
      (id) => item.task.dependencies?.find((dependency) => dependency.id === id)?.title ?? id,
    )
    if (blockers.length > 0)
      return (
        <section aria-label="Closed dependencies" className="rounded-lg border border-border px-3 py-3">
          <h3 className="text-xs font-medium text-muted">Closed without merging</h3>
          <ul className="mt-1 space-y-0.5 text-sm">
            {blockers.map((title) => (
              <li key={title}>{title}</li>
            ))}
          </ul>
        </section>
      )
  }
  // Any other decision shows what the last run reported, where one did.
  const latest = jobs.find((entry) => entry.summary.trim())
  return latest ? (
    <section aria-label="Latest run" className="rounded-lg border border-border px-3 py-3">
      <h4 className="text-xs font-medium text-muted">{stageLabel(latest.job.stage)}</h4>
      <ContextProse className="mt-1">{latest.summary}</ContextProse>
    </section>
  ) : (
    <p className="text-sm text-muted">No run has reported yet.</p>
  )
}

// A review round's verdict and each seat's own notes.
function PanelFeedback({ panel }: { panel: Extract<TimelineEntry, { type: 'panel' }> }) {
  const reviewed = panel.seats.filter((seat) => seat.review)
  const changes = reviewed.filter((seat) => seat.review?.verdict === 'changes_requested')
  return (
    <div className="space-y-2 text-sm">
      <p className="text-muted">
        Round {panel.round}: {changes.length} of {panel.seats.length} asked for changes
      </p>
      {(changes.length > 0 ? changes : reviewed).map((seat) => (
        <div key={seat.seat} className="min-w-0">
          <p className="text-xs font-medium text-muted">Seat {seat.seat}</p>
          <MarkdownProse className="markdown-demoted text-sm">
            {seat.review?.feedback.trim() || seat.review?.summary.trim() || ''}
          </MarkdownProse>
        </div>
      ))}
    </div>
  )
}

// Authored or agent-written prose in a context card: Markdown in the card's
// own type size and color, with headings no larger than the card's text.
function ContextProse({ children, className = '' }: { children: string; className?: string }) {
  return (
    <div className={`break-words text-sm ${className}`.trim()}>
      <MarkdownProse className="markdown-inherit markdown-demoted">{children}</MarkdownProse>
    </div>
  )
}

function stageLabel(stage: string) {
  return stage ? `${stage.charAt(0).toUpperCase()}${stage.slice(1)}` : 'Run'
}

// What triage recorded when it parked the task, read from the bounded
// detail's complete-ledger summary, never the event page
// (component-web-task-surfaces invariant 25; component-http-api, Bounded detail view).
function ParkReason({ item }: { item: ActivityItem }) {
  const reason = item.summaries?.park_reason
  if (!reason) return <p className="text-sm text-muted">Triage recorded no reason.</p>
  const lists = [
    { label: 'Open questions', entries: reason.questions ?? [] },
    { label: 'Risks', entries: reason.risks ?? [] },
  ].filter((list) => list.entries.length > 0)
  return (
    <div className="space-y-2" data-park-reason>
      <section aria-label="Triage summary" className="rounded-lg border border-border px-3 py-3">
        <h4 className="text-xs font-medium text-muted">Triage summary</h4>
        {reason.summary ? (
          <ContextProse className="mt-1">{reason.summary}</ContextProse>
        ) : (
          <p className="mt-1 whitespace-pre-wrap break-words text-sm">Triage stated no summary.</p>
        )}
      </section>
      {lists.map((list) => (
        <section key={list.label} aria-label={list.label} className="rounded-lg border border-border px-3 py-3">
          <h4 className="text-xs font-medium text-muted">{list.label}</h4>
          <ul className="mt-1 list-disc space-y-0.5 pl-5 text-sm">
            {list.entries.map((entry, index) => (
              <li key={`${index}:${entry}`} className="break-words">
                <MarkdownProse className="markdown-inherit markdown-demoted">{entry}</MarkdownProse>
              </li>
            ))}
          </ul>
        </section>
      ))}
      <p className="text-xs text-faint">
        Recorded by triage <time dateTime={reason.at}>{relativeTime(reason.at)}</time>
        {reason.truncated ? ' · shortened; open the task for the full text' : ''}
      </p>
    </div>
  )
}

// The dispatch failure that exhausted dispatch: the latest recorded one.
function DispatchFailure({ item }: { item: ActivityItem }) {
  const failure = item.summaries?.dispatch_failure
  if (!failure) return <p className="text-sm text-muted">Dispatch recorded no failure.</p>
  return (
    <div className="space-y-2" data-dispatch-failure>
      <section aria-label="Last dispatch failure" className="rounded-lg border border-border px-3 py-3">
        <h4 className="text-xs font-medium text-muted">
          Last dispatch failure
          {failure.attempt != null && failure.max_attempts != null
            ? ` · Attempt ${failure.attempt} of ${failure.max_attempts}`
            : ''}
        </h4>
        <p className="mt-1 whitespace-pre-wrap break-words rounded-md bg-failure-soft px-2.5 py-2 font-mono text-xs text-failure">
          {failure.error}
        </p>
      </section>
      <p className="text-xs text-faint">
        Recorded by dispatch <time dateTime={failure.at}>{relativeTime(failure.at)}</time>
        {failure.truncated ? ' · shortened; open the task for the full text' : ''}
      </p>
    </div>
  )
}

function CheckpointContext({ item }: { item: ActivityItem }) {
  const { workspace } = useWorkspaceSelection()
  // The server names the order the agent is waiting in; its checkpoint is
  // the question and the documents it cites.
  const { data: action, isPending } = useNextAction(item.task.id)
  const checkpoint = item.work_orders?.find((order) => order.id === action?.current_order?.id)?.checkpoint
  // The cited documents decide which proposals this question shows, whoever
  // authored them (req-operator-next-action AC-1.6, AC-2.3; req-260820-394cac
  // AC-2.3).
  const proposed = citedDocumentsOf(checkpoint?.citations ?? []).filter((document) => document.proposals.length > 0)
  const proposedDecisions = citedDecisionsOf(checkpoint?.citations ?? []).filter(
    (decision) => decision.proposals.length > 0,
  )
  if (isPending) return <Skeleton className="h-24" />
  return (
    <div className="space-y-3">
      <section aria-label="Agent checkpoint" className="rounded-lg border border-border px-3 py-3">
        <h3 className="text-xs font-medium text-muted">The agent asks</h3>
        {checkpoint?.decision_request ? (
          <ContextProse className="mt-1">{checkpoint.decision_request}</ContextProse>
        ) : (
          <p className="mt-1 whitespace-pre-wrap break-words text-sm">
            The agent stopped without a structured question.
          </p>
        )}
        {(checkpoint?.citations?.length ?? 0) > 0 && (
          <ul className="mt-2 space-y-1 text-xs text-muted">
            {checkpoint?.citations?.map((citation) =>
              citation.document_kind === 'decision' ? (
                <li key={`${citation.document_id}:${citation.statement_or_section_id ?? ''}`} className="break-words">
                  <Link
                    to="/w/$workspaceId/decisions/$decisionId"
                    params={{ workspaceId: workspace, decisionId: citation.document_id }}
                    className="text-primary hover:underline"
                  >
                    {citation.document_id}
                  </Link>{' '}
                  · {citation.document_title}
                  {citation.statement_or_section_id ? ` Cites clause ${citation.statement_or_section_id}.` : ''}{' '}
                  {citation.confirmed_successor_id
                    ? `Replaced by ${citation.confirmed_successor_id}.`
                    : 'No confirmed replacement.'}
                </li>
              ) : (
                <li key={`${citation.document_kind}:${citation.document_id}`} className="break-words">
                  {citation.document_title} ({citation.document_id}) cites v{citation.cited_version}
                  {citation.statement_or_section_id ? ` ${citation.statement_or_section_id}` : ''}; current v
                  {citation.current_confirmed_version}
                </li>
              ),
            )}
          </ul>
        )}
      </section>
      {proposedDecisions.length > 0 && (
        <section
          aria-label="Proposed replacements of cited decisions"
          className="rounded-lg border border-border px-3 py-3"
        >
          <h3 className="text-xs font-medium text-muted">Proposed replacements of the cited decisions</h3>
          <ul className="mt-1 space-y-2 text-sm">
            {proposedDecisions.flatMap((decision) =>
              decision.proposals.map((proposal) => (
                <li key={proposal.id} className="break-words">
                  <Link
                    to="/w/$workspaceId/decisions/$decisionId"
                    params={{ workspaceId: workspace, decisionId: proposal.id }}
                    className="text-primary hover:underline"
                  >
                    {proposal.id}
                  </Link>{' '}
                  · {decisionHeadline(proposal.title)}
                  {proposal.confirm_withheld_reason && (
                    <p className="text-xs text-muted">{proposal.confirm_withheld_reason}</p>
                  )}
                </li>
              )),
            )}
          </ul>
        </section>
      )}
      {proposed.length > 0 && (
        <section
          aria-label="Pending revisions of cited documents"
          className="rounded-lg border border-border px-3 py-3"
        >
          <h3 className="text-xs font-medium text-muted">Pending revisions of the cited documents</h3>
          <ul className="mt-1 space-y-2 text-sm">
            {proposed.flatMap((document) =>
              document.proposals.map((proposal) => {
                const [first] = document.citations
                return (
                  <li key={`${document.key}:${proposal.version ?? 0}`} className="space-y-1 break-words">
                    {first.document_kind === 'requirement' ? (
                      <Link
                        to="/w/$workspaceId/requirements"
                        params={{ workspaceId: workspace }}
                        search={{ requirement: first.document_id, tab: 'changes', target: proposal.version }}
                        className="text-primary hover:underline"
                      >
                        {documentName(document)}
                      </Link>
                    ) : (
                      <Link
                        to="/w/$workspaceId/system-design"
                        params={{ workspaceId: workspace }}
                        search={{ document: first.document_id, tab: 'changes', target: proposal.version }}
                        className="text-primary hover:underline"
                      >
                        {documentName(document)}
                      </Link>
                    )}
                    {proposal.version != null && ` v${proposal.version}`}
                    {/* With no confirmed version there is no base to compare; the link opens the proposal. */}
                    {proposal.version != null && document.currentConfirmedVersion > 0 && (
                      <CheckpointProposalDiff
                        kind={first.document_kind}
                        documentId={first.document_id}
                        baseVersion={document.currentConfirmedVersion}
                        proposedVersion={proposal.version}
                      />
                    )}
                  </li>
                )
              }),
            )}
          </ul>
        </section>
      )}
    </div>
  )
}

// A plan split at its five required headings, after its opening What
// changes section when it has one (req-readable-agent-text AC-2.4), under a
// header naming the version, the served requirements, and who submitted it. A
// plan without the five headings renders whole through the task-detail plan
// card.
function PlanContext({ item, spec }: { item: ActivityItem; spec: SpecVersion }) {
  const sections = splitPlanSections(spec.content)
  const planner = item.work_orders
    ?.filter((order) => order.stage === 'spec' && order.agent)
    .sort((a, b) => a.queue_entered_at.localeCompare(b.queue_entered_at))
    .at(-1)
  const submittedBy = planner
    ? ` by the plan agent (${[planner.agent, planner.model].filter(Boolean).join(' · ')})`
    : ''
  const requirements = item.task.context?.requirements ?? []
  return (
    <section aria-label="Plan" data-plan-context className="space-y-4">
      <header className="space-y-1.5">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-base font-semibold">Plan v{spec.version}</h3>
          {requirements.map((requirement) => (
            <span
              key={requirement.id}
              className="inline-flex min-w-0 max-w-full items-center gap-1 rounded border border-border px-1.5 py-0.5 text-xs"
            >
              <span className="font-mono text-primary">{requirement.id}</span>
              <span className="min-w-0 truncate">{requirement.title}</span>
            </span>
          ))}
        </div>
        <p className="text-xs text-muted" data-plan-submitted>
          Submitted {absoluteTime(spec.created_at)}
          {submittedBy}.
        </p>
      </header>
      {sections ? (
        <>
          {sections.preamble && (
            <div data-plan-preamble>
              <MarkdownProse className="text-sm">{sections.preamble}</MarkdownProse>
            </div>
          )}
          {sections.sections.map(({ heading, body }) => (
            <section key={heading} aria-label={heading} data-plan-section={heading}>
              <h4 className="mb-1.5 text-xs font-medium text-muted">{heading}</h4>
              {heading === 'Files touched' ? (
                <PlanFiles section={body} />
              ) : (
                <MarkdownProse className="text-sm">{body}</MarkdownProse>
              )}
            </section>
          ))}
        </>
      ) : (
        <SpecCard spec={spec} overflowExpandable routeVariant="sheet" />
      )}
    </section>
  )
}

function PlanFiles({ section }: { section: string }) {
  const { intro, files } = planFiles(section)
  if (files.length === 0) return <MarkdownProse className="text-sm">{section}</MarkdownProse>
  return (
    <div className="space-y-2">
      {intro && (
        <div data-plan-files-intro>
          <MarkdownProse className="text-sm">{intro}</MarkdownProse>
        </div>
      )}
      <ul className="divide-y divide-border rounded-md border border-border">
        {files.map((file, index) => (
          <li key={`${index}:${file.path}`} className="min-w-0 px-3 py-2">
            <code className="break-all font-mono text-xs">{file.path}</code>
            {file.note && (
              <div className="mt-0.5 break-words text-xs text-muted">
                <MarkdownProse className="markdown-inherit markdown-demoted">{file.note}</MarkdownProse>
              </div>
            )}
          </li>
        ))}
      </ul>
    </div>
  )
}
