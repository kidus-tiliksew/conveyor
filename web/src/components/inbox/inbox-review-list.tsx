import { Link } from '@tanstack/react-router'
import { Flame } from 'lucide-react'
import type { InboxItem } from '../../lib/types'
import { cn, fullTime } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { Untrusted } from '../reports/report-card'
import { reportInboxReasonText } from '../reports/report-inbox-reason'
import { isReplyMessage, REPLY_SOURCE_TEXT } from '../reports/report-text'
import { InlineMarkdown } from '../ui/markdown-prose'
import { pullRequestLabel } from './decision-card'
import { Kbd } from './inbox-keyboard'
import { compactAge, DueChip, inboxKind, itemKind, KindIcon, toneBar, UnblocksMark, useMinuteClock } from './inbox-kind'
import { type InboxSearch, isReviewBand, type ReviewBand, reviewBandLabels } from './inbox-search'
import { inboxItemKey } from './inbox-selection'
import { knownTier, proposalAge, proposalHeadline, tierLabels } from './proposal-card'

// The Inbox's review list: decisions, then feedback. One compact row per item,
// in the server's order, with a heading where each band starts. The heading
// only marks the boundary the server set, so the list stays one list with one
// selection. A row shows the kind's icon in its tone and the kind, a proposal's
// version, the age, the title clamped to two lines, why a reopened or returned
// report is back, and a meta line of urgency marks and the pull request only
// when there is one to show. A row the header counts as urgent carries one
// urgent mark, so the count can be traced to its rows. A row carries no choice
// control, so nobody acts on an item before reading it. It is a link that
// names the item in `selected`, so the selection survives reload and browser
// history. The link covers the whole row through a stretched overlay; a task's
// pull request link sits above it, outside the row's link, so it opens the
// pull request without selecting the row.
export function InboxReviewList({
  items,
  selectedKey,
  urgentKeys,
  search,
}: {
  items: InboxItem[]
  selectedKey: string | undefined
  urgentKeys: ReadonlySet<string>
  search: InboxSearch
}) {
  return (
    <div className="min-w-0 space-y-5">
      {bandRuns(items).map((run, index) => (
        <div key={run.band} data-review-band={run.band} className="min-w-0">
          <div className="mb-2 flex items-center gap-2">
            <h2 className="text-sm font-semibold">{reviewBandLabels[run.band]}</h2>
            <span className="text-xs text-muted">{run.items.length}</span>
            {index === 0 && (
              <span className="ml-auto hidden items-center gap-1 text-[11px] text-faint md:flex" data-move-hint>
                <Kbd>j</Kbd>
                <Kbd>k</Kbd>
                move
              </span>
            )}
          </div>
          <ul aria-label={reviewListLabels[run.band]} className="space-y-0.5">
            {run.items.map((item) => {
              const key = inboxItemKey(item)
              return (
                <li key={key}>
                  <InboxRow
                    item={item}
                    rowKey={key}
                    selected={key === selectedKey}
                    urgent={urgentKeys.has(key)}
                    search={search}
                  />
                </li>
              )
            })}
          </ul>
        </div>
      ))}
    </div>
  )
}

const reviewListLabels: Record<ReviewBand, string> = { decisions: 'Decision list', feedback: 'Feedback list' }

// Cuts the list where the server's band changes. The server lists each band in
// one run, so the rows on screen keep the order of `items`, which selection
// and the movement keys follow.
function bandRuns(items: InboxItem[]) {
  const runs: { band: ReviewBand; items: InboxItem[] }[] = []
  for (const item of items) {
    if (!isReviewBand(item.band)) continue
    const last = runs.at(-1)
    if (last?.band === item.band) last.items.push(item)
    else runs.push({ band: item.band, items: [item] })
  }
  return runs
}

function InboxRow({
  item,
  rowKey,
  selected,
  urgent,
  search,
}: {
  item: InboxItem
  rowKey: string
  selected: boolean
  urgent: boolean
  search: InboxSearch
}) {
  const { workspace } = useWorkspaceSelection()
  const now = useMinuteClock()
  const row = describeRow(item, now)
  const kind = itemKind(item)
  const { tone } = inboxKind(kind)
  const pullRequest =
    item.kind === 'document_proposal' || item.kind === 'feedback_report' ? undefined : item.pull_request
  return (
    <div
      data-inbox-row-item={rowKey}
      className={cn(
        'relative min-w-0 overflow-hidden rounded-lg border px-3 py-2 transition-colors',
        selected ? 'border-edge bg-card shadow-sm' : 'border-transparent hover:bg-card/60',
      )}
    >
      <span
        aria-hidden
        data-row-accent={selected ? tone : undefined}
        className={cn('absolute inset-y-2 left-0 w-[3px] rounded-r', selected ? toneBar[tone] : 'bg-transparent')}
      />
      <Link
        to="/w/$workspaceId/inbox"
        params={{ workspaceId: workspace }}
        search={{ ...search, selected: rowKey }}
        resetScroll={false}
        data-inbox-row={rowKey}
        aria-current={selected ? 'true' : undefined}
        className="block min-w-0 outline-none after:absolute after:inset-0 after:rounded-lg after:content-[''] focus-visible:after:outline-2 focus-visible:after:outline-offset-[-2px] focus-visible:after:outline-primary"
      >
        <span className="flex min-w-0 items-center gap-1.5 text-xs">
          <KindIcon kind={kind} />
          <span data-row-kind className="min-w-0 truncate font-medium text-muted">
            {row.kind}
          </span>
          {row.version && <span className="shrink-0 font-mono text-faint">{row.version}</span>}
          {row.age && (
            <time
              data-row-age
              dateTime={row.age.dateTime}
              title={row.age.absolute}
              className="ml-auto shrink-0 text-[11px] tabular-nums text-faint"
            >
              {row.age.compact}
            </time>
          )}
        </span>
        <span
          data-row-title
          title={row.title}
          className={cn(
            'mt-0.5 line-clamp-2 break-words text-sm leading-5',
            selected ? 'font-semibold' : 'font-medium',
          )}
        >
          {/* A report's text is untrusted data: a plain text node, never
              Markdown (component-feedback-reports invariant 5). */}
          {row.plain ? <Untrusted>{row.title}</Untrusted> : <InlineMarkdown>{row.title}</InlineMarkdown>}
        </span>
        {row.source && (
          <span data-row-reply-source className="mt-0.5 block text-xs text-muted">
            {row.source}
          </span>
        )}
        {row.reason && (
          <span data-row-reason={row.reasonKey} className="mt-0.5 block text-xs text-muted">
            {row.reason}
          </span>
        )}
      </Link>
      {(urgent || row.blocks > 0 || row.deadline || pullRequest) && (
        <span className="mt-1 flex min-w-0 flex-wrap items-center gap-1.5 text-xs">
          {urgent && <UrgentMark />}
          <UnblocksMark count={row.blocks} />
          <DueChip deadline={row.deadline} />
          {pullRequest && (
            <a
              data-row-pull-request
              href={pullRequest.url}
              target="_blank"
              rel="noreferrer"
              title={pullRequestLabel(pullRequest)}
              className="relative z-10 truncate font-mono text-primary hover:underline"
            >
              {pullRequest.number != null ? `PR #${pullRequest.number}` : 'PR'}
            </a>
          )}
        </span>
      )}
    </div>
  )
}

// The one mark that traces a row to the header's urgent count: the decision
// unblocks other tasks or is due within three hours.
function UrgentMark() {
  return (
    <span
      role="note"
      aria-label="Urgent"
      title="Unblocks other tasks or is due within three hours"
      data-row-urgent
      className="inline-flex shrink-0 items-center gap-1 rounded bg-attention-soft px-1.5 font-medium text-attention"
    >
      <Flame aria-hidden className="size-3" />
      Urgent
    </span>
  )
}

const reportRowKinds: Record<string, string> = {
  error: 'Production error',
  alert: 'Production alert',
  message: 'Production message',
}

// The first line of a report's summary that holds more than white space,
// which a row shows as its title. The detail shows the whole summary.
export function reportRowTitle(summary: string) {
  const lines = summary.split(/\r\n|[\n\r\u0085\u2028\u2029]/)
  return (lines.find((line) => line.trim() !== '') ?? '').trim()
}

function describeRow(item: InboxItem, now: number) {
  const report = item.report
  if (item.kind === 'feedback_report' && report) {
    const compact = compactAge(item.last_event_at, now)
    return {
      kind: reportRowKinds[report.kind] ?? 'Production report',
      title: reportRowTitle(report.summary),
      // A reply message says where it came from in place of an environment;
      // a watcher's report row stays as it is (component-feedback-reports v9
      // invariant 38).
      source: isReplyMessage(report) ? REPLY_SOURCE_TEXT : '',
      // Why a reopened or returned report is back, from the served reason
      // alone (component-feedback-reports invariant 33).
      reason: reportInboxReasonText(report.in_inbox_reason),
      reasonKey: report.in_inbox_reason,
      plain: true,
      version: '',
      blocks: 0,
      deadline: undefined,
      age:
        item.last_event_at && compact
          ? { compact, dateTime: item.last_event_at, absolute: fullTime(item.last_event_at) }
          : null,
    }
  }
  const proposal = item.proposal
  if (item.kind === 'document_proposal' && proposal) {
    const known = knownTier(proposal.tier)
    const kind = known ? `${tierLabels[proposal.tier]} proposal` : 'Document proposal'
    const age = proposalAge(proposal)
    return {
      kind,
      title: proposalHeadline(proposal),
      source: '',
      reason: '',
      reasonKey: undefined,
      plain: false,
      version: proposal.version == null ? '' : `v${proposal.version}`,
      blocks: 0,
      deadline: item.deadline,
      age: age ? { compact: compactAge(age.since, now), dateTime: age.dateTime, absolute: age.absolute } : null,
    }
  }
  const compact = compactAge(item.last_event_at, now)
  return {
    kind: item.next_action?.label ?? 'Decision',
    title: item.task?.title ?? '',
    source: '',
    reason: '',
    reasonKey: undefined,
    plain: false,
    version: '',
    blocks: item.next_action?.blocks?.length ?? 0,
    deadline: item.deadline ?? item.next_action?.deadline,
    age:
      item.last_event_at && compact
        ? { compact, dateTime: item.last_event_at, absolute: fullTime(item.last_event_at) }
        : null,
  }
}
