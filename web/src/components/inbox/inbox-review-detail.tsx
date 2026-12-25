import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { ArrowLeft } from 'lucide-react'
import { useEffect, useRef } from 'react'
import { fetchFeedbackReport } from '../../lib/api'
import type { FeedbackReport, InboxItem } from '../../lib/types'
import { cn, fullTime, relativeTime } from '../../lib/utils'
import { useLiveStatusRefresh } from '../feedback/use-live-status-refresh'
import { feedbackReportQueryKey } from '../reports/query-keys'
import { ReportCard, Untrusted } from '../reports/report-card'
import { reportInboxReasonText } from '../reports/report-inbox-reason'
import { reportNeedsTimedRead, reportPending } from '../reports/report-list'
import { isReplyMessage, REPLY_SOURCE_TEXT } from '../reports/report-text'
import { reportActBlocked, useReportAct } from '../reports/use-report-act'
import { withQuerySignal } from '../task/use-task-detail'
import { DecisionDetail } from './decision-card'
import { KindPill } from './inbox-kind'
import { reportRowTitle } from './inbox-review-list'
import { type InboxSearch, isReviewBand, reviewBandLabels } from './inbox-search'
import { ProposalDetail } from './proposal-card'
import { nextActionsQueryKey } from './use-next-actions'

// The detail view beside the review list, for a decision or a report.
// From md up it is always shown and pinned while the page scrolls, with its
// body scrolling inside and its choices kept in view. Below md it replaces
// the list only while `selected` names an item, with a Back link that clears
// `selected` and keeps every other filter. The item's view is keyed by
// workspace and item, so its reads, composer and mutations start fresh on
// every selection and a late result never shows under another one. Below md
// the row that opened the item has just gone, so focus moves to the item's
// heading; it stays put from md up, where the list is still on screen.
export function InboxReviewDetail({
  item,
  itemKey,
  workspace,
  explicit,
  search,
  onActed,
}: {
  item: InboxItem | undefined
  itemKey: string | undefined
  workspace: string
  explicit: boolean
  search: InboxSearch
  onActed: () => void
}) {
  const root = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (!explicit || !itemKey || window.matchMedia('(min-width: 48rem)').matches) return
    root.current?.querySelector<HTMLElement>('[data-detail-title]')?.focus({ preventScroll: true })
    root.current?.scrollIntoView({ block: 'start' })
  }, [explicit, itemKey])
  return (
    <div
      ref={root}
      data-inbox-detail={itemKey}
      className={cn(
        'min-w-0 scroll-mt-5 flex-col md:sticky md:top-4 md:flex md:max-h-[calc(100dvh-7rem)]',
        explicit ? 'flex' : 'hidden',
      )}
    >
      <Link
        to="/w/$workspaceId/inbox"
        params={{ workspaceId: workspace }}
        search={{ ...search, selected: undefined }}
        resetScroll={false}
        data-inbox-back
        className="mb-2 inline-flex items-center gap-1 self-start text-xs font-medium text-primary hover:underline md:hidden"
      >
        <ArrowLeft className="size-3.5" />
        {isReviewBand(search.band) ? `Back to ${reviewBandLabels[search.band].toLowerCase()}` : 'Back to the Inbox'}
      </Link>
      {item?.kind === 'feedback_report' && item.report ? (
        <ReportDetail key={`${workspace}:${itemKey}`} item={item} report={item.report} workspace={workspace} />
      ) : item?.kind === 'document_proposal' && item.proposal ? (
        <ProposalDetail key={`${workspace}:${itemKey}`} item={item} proposal={item.proposal} onActed={onActed} />
      ) : item?.task ? (
        <DecisionDetail key={`${workspace}:${itemKey}`} item={item} task={item.task} onActed={onActed} />
      ) : null}
    </div>
  )
}

const reportDetailKinds: Record<string, string> = {
  error: 'Production error',
  alert: 'Production alert',
  message: 'Production message',
}

/**
 * The selected report from production: the report card of the task, crate,
 * and Monitor pages, with the same acts (component-feedback-reports
 * invariants 25 and 26; req-operator-next-action AC-2.12). The card reads its
 * report through the shared `['feedback-reports', workspace]` prefix, so an
 * act, a stream frame, and the read after an unknown answer refresh it as
 * they refresh every other copy, and the 60-second and pending reads of
 * invariant 27 time it: a pending link search and a pending fix status share
 * the six 10-second reads. The Inbox answer seeds it, and a newer Inbox
 * answer replaces an older read. A reply message sets no 60-second read
 * (v9 invariant 27).
 *
 * The header states why a reopened or returned report is in the Inbox, from
 * the served `in_inbox_reason` alone (invariant 33). A returned report says
 * that the problem was seen on a build with the fix, as a past fact, because
 * the card's fix status follows the latest entry and can differ.
 *
 * No shortcut key reaches the card: it carries no `data-shortcut` control.
 * `ReportActWatcher` follows the card's acts.
 */
function ReportDetail({ item, report, workspace }: { item: InboxItem; report: FeedbackReport; workspace: string }) {
  const queryClient = useQueryClient()
  const queryKey = feedbackReportQueryKey(workspace, report.id)
  const inboxUpdatedAt = queryClient.getQueryState(nextActionsQueryKey(workspace))?.dataUpdatedAt ?? 0
  const query = useQuery({
    queryKey,
    queryFn: (context) => withQuerySignal(context, (signal) => fetchFeedbackReport(workspace, report.id, signal)),
    initialData: report,
    initialDataUpdatedAt: inboxUpdatedAt,
    staleTime: Number.POSITIVE_INFINITY,
    retry: false,
    refetchOnMount: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  // A newer Inbox answer replaces an older report read, so the card never
  // shows less than the row beside it.
  useEffect(() => {
    const state = queryClient.getQueryState(queryKey)
    if (!state || state.dataUpdatedAt >= inboxUpdatedAt || state.fetchStatus === 'fetching') return
    queryClient.setQueryData(queryKey, report, { updatedAt: inboxUpdatedAt })
  }, [queryClient, queryKey, report, inboxUpdatedAt])
  const shown = query.data ?? report
  useLiveStatusRefresh({
    queryKey,
    shown: reportNeedsTimedRead(shown) ? 1 : 0,
    pending: reportPending(shown),
    hasAnswer: query.data !== undefined,
    dataUpdatedAt: query.dataUpdatedAt,
    errorUpdatedAt: query.errorUpdatedAt,
    isFetching: query.isFetching,
    isPaused: query.isPaused,
    refetch: query.refetch,
  })

  const title = reportRowTitle(shown.summary)
  const inboxReason = reportInboxReasonText(shown.in_inbox_reason)
  return (
    <article
      data-inbox-item="feedback_report"
      aria-label={title || 'Report from production'}
      className="flex min-h-0 min-w-0 flex-1 flex-col rounded-xl border border-border bg-card md:overflow-hidden"
    >
      <div className="min-h-0 min-w-0 flex-1 space-y-3 overflow-y-auto px-5 pb-5 pt-5">
        <div className="flex flex-wrap items-center gap-2">
          <KindPill kind="feedback_report" label={reportDetailKinds[shown.kind] ?? 'Production report'} />
          {/* A reply message says where it came from in place of an
              environment. A watcher's report keeps its header as it is
              (component-feedback-reports v9 invariant 38). */}
          {isReplyMessage(shown) && (
            <span data-report-detail-reply-source className="text-xs text-muted">
              {REPLY_SOURCE_TEXT}
            </span>
          )}
          {item.last_event_at && (
            <time
              data-report-entered
              dateTime={item.last_event_at}
              title={fullTime(item.last_event_at)}
              className="ml-auto text-xs text-faint"
            >
              Added {relativeTime(item.last_event_at)}
            </time>
          )}
        </div>
        {/* The heading is the row's title, clamped to three lines; the card
            below prints the whole summary. */}
        <h2
          data-detail-title
          tabIndex={-1}
          title={title}
          className="line-clamp-3 break-words text-lg font-semibold leading-snug outline-none"
        >
          <Untrusted>{title}</Untrusted>
        </h2>
        {inboxReason && (
          <p data-report-inbox-reason={shown.in_inbox_reason} className="text-sm text-muted">
            {inboxReason}
          </p>
        )}
        <ReportCard report={shown} />
      </div>
    </article>
  )
}

/**
 * Follows the acts of one report the Inbox lists or holds. The card's act
 * state is shared by workspace and report outside any component, so this
 * sees an act sent from the detail even after the selection moved on or a
 * list refresh dropped the report: the page keeps it mounted while the act
 * holds its report. `onStarted` runs when an act is sent. When an act that
 * was on its way or unresolved ends, the Inbox and the attention count of the
 * captured workspace read again. `recorded` is true for an act this page
 * sent that the server answered with 200, also when it changed nothing
 * because the same act was already recorded. A refusal, an unknown answer, and
 * an act that was not sent, because the browser was offline or the person
 * cancelled it, resolve nothing
 * (component-next-action v18 invariant 37).
 */
export function ReportActWatcher({
  workspace,
  reportId,
  onStarted,
  onSettled,
}: {
  workspace: string
  reportId: string
  onStarted: () => void
  onSettled: (recorded: boolean) => void
}) {
  const queryClient = useQueryClient()
  const { state } = useReportAct(workspace, reportId)
  const started = useRef(onStarted)
  started.current = onStarted
  const settled = useRef(onSettled)
  settled.current = onSettled
  const previous = useRef(state)
  useEffect(() => {
    const before = previous.current
    previous.current = state
    if (before === state) return
    if (!reportActBlocked(before) && state.phase === 'sending') {
      started.current()
      return
    }
    // An act settles when it is no longer on its way or being read again:
    // with a 200 (idle), a refusal or another failure (failed), or an unknown
    // answer whose read again failed (stale). A stale report stays blocked
    // for every act until a read answers; it is not a 200.
    if (!actInFlight(before) || actInFlight(state)) return
    // A 200 ends `sending` with `idle`, also one that changed nothing; every
    // other answer ends it another way.
    settled.current(before.phase === 'sending' && state.phase === 'idle')
    void queryClient.invalidateQueries({ queryKey: nextActionsQueryKey(workspace) })
    void queryClient.invalidateQueries({ queryKey: ['pending-proposals', workspace] })
  }, [state, queryClient, workspace])
  return null
}

// An act on its way, or an unknown answer whose read again is on its way.
function actInFlight(state: ReturnType<typeof useReportAct>['state']) {
  return state.phase === 'sending' || state.phase === 'checking'
}
