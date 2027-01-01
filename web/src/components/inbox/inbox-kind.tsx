import {
  AlertTriangle,
  CircleDot,
  CircleHelp,
  ClipboardCheck,
  FileText,
  GitMerge,
  GitPullRequestClosed,
  type LucideIcon,
  PauseCircle,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Siren,
} from 'lucide-react'
import { useSyncExternalStore } from 'react'
import type { InboxItem } from '../../lib/types'
import { cn, fullTime } from '../../lib/utils'

// The inbox's kind presentation (component-next-action). Each
// next-action kind, and a document proposal, maps to one icon and one tone.
// The tone says what sort of call it is, so the attention tone is left for
// urgency alone: a decision that unblocks other tasks or one due soon. The
// attention variant stays the only alarm colour (component-web-dashboard).
export type InboxTone = 'gate' | 'ship' | 'question' | 'broken' | 'document' | 'neutral'

const kinds: Record<string, { tone: InboxTone; icon: LucideIcon }> = {
  plan_approval: { tone: 'gate', icon: ClipboardCheck },
  plan_revision: { tone: 'gate', icon: ClipboardCheck },
  merge_approval: { tone: 'ship', icon: GitMerge },
  merge_execution: { tone: 'ship', icon: GitMerge },
  check_hold: { tone: 'broken', icon: AlertTriangle },
  kit_change: { tone: 'gate', icon: ShieldAlert },
  agent_question: { tone: 'question', icon: CircleHelp },

  review_bounce_limit: { tone: 'broken', icon: RotateCcw },
  job_failure: { tone: 'broken', icon: AlertTriangle },
  merge_conflict: { tone: 'broken', icon: GitPullRequestClosed },
  dispatch_exhausted: { tone: 'broken', icon: AlertTriangle },
  verification_disposition: { tone: 'broken', icon: AlertTriangle },
  document_proposal: { tone: 'document', icon: FileText },
  // A problem a watcher reported from production (component-feedback-reports
  // invariant 19). It is not urgent by itself, so it takes no attention tone.
  feedback_report: { tone: 'broken', icon: Siren },
  parked: { tone: 'neutral', icon: PauseCircle },
  stalled: { tone: 'neutral', icon: PauseCircle },
  blocked: { tone: 'neutral', icon: PauseCircle },
  retrying: { tone: 'neutral', icon: RefreshCw },
}

export function inboxKind(kind: string | undefined) {
  return kinds[kind ?? ''] ?? { tone: 'neutral' as const, icon: CircleDot }
}

// The kind an inbox item presents: `document_proposal` for a proposal,
// `feedback_report` for a report from production, else its next action's kind.
export function itemKind(item: InboxItem) {
  if (item.kind === 'document_proposal' || item.kind === 'feedback_report') return item.kind
  return item.next_action?.kind ?? ''
}

export const toneText: Record<InboxTone, string> = {
  gate: 'text-primary',
  ship: 'text-positive',
  question: 'text-info',
  broken: 'text-failure',
  document: 'text-document',
  neutral: 'text-muted',
}

export const tonePill: Record<InboxTone, string> = {
  gate: 'bg-primary-soft text-primary',
  ship: 'bg-positive-soft text-positive',
  question: 'bg-info-soft text-info',
  broken: 'bg-failure-soft text-failure',
  document: 'bg-document-soft text-document',
  neutral: 'bg-surface text-muted',
}

export const toneBar: Record<InboxTone, string> = {
  gate: 'bg-primary',
  ship: 'bg-positive',
  question: 'bg-info',
  broken: 'bg-failure',
  document: 'bg-document',
  neutral: 'bg-edge',
}

export function KindIcon({ kind, className }: { kind: string; className?: string }) {
  const { tone, icon: Icon } = inboxKind(kind)
  return <Icon aria-hidden data-kind-tone={tone} className={cn('size-3.5 shrink-0', toneText[tone], className)} />
}

// The server's label for a kind, as a pill in the kind's tone with its icon.
export function KindPill({ kind, label, className }: { kind: string; label: string; className?: string }) {
  const { tone } = inboxKind(kind)
  return (
    <span
      data-decision-label
      data-kind-tone={tone}
      className={cn(
        'inline-flex min-w-0 items-center gap-1.5 rounded-md px-2 py-0.5 text-xs font-semibold',
        tonePill[tone],
        className,
      )}
    >
      <KindIcon kind={kind} className="text-current" />
      <span className="min-w-0 truncate">{label}</span>
    </span>
  )
}

// A deadline within this many minutes is urgent.
export const URGENT_MINUTES = 180

// The client clock, ticking once a minute while any inbox reader is mounted,
// so countdown chips, compact ages and the urgent count move with time and
// every reader shares one timer.
const clockListeners = new Set<() => void>()
let clockNow = Date.now()
let clockTimer: number | undefined
function subscribeClock(listener: () => void) {
  clockListeners.add(listener)
  if (clockTimer === undefined) {
    clockNow = Date.now()
    clockTimer = window.setInterval(() => {
      clockNow = Date.now()
      for (const notify of clockListeners) notify()
    }, 60_000)
  }
  return () => {
    clockListeners.delete(listener)
    if (clockListeners.size === 0 && clockTimer !== undefined) {
      window.clearInterval(clockTimer)
      clockTimer = undefined
    }
  }
}
export function useMinuteClock() {
  return useSyncExternalStore(
    subscribeClock,
    () => clockNow,
    () => clockNow,
  )
}

// Time until the deadline and its countdown text: "due in 1h 32m", "due in
// 2d", or "<x> overdue". `exact` is the unrounded minutes, compared with the
// urgency threshold; `minutes` is rounded for display and is negative once
// the deadline has passed at all. Read from the client clock, the same way in
// the row, the detail and the summary's urgent count.
export function countdown(deadline: string, now = Date.now()) {
  const exact = (new Date(deadline).getTime() - now) / 60_000
  const minutes = exact < 0 ? Math.min(-1, Math.round(exact)) : Math.round(exact)
  const abs = Math.abs(minutes)
  const span =
    abs < 60
      ? `${abs}m`
      : abs < 24 * 60
        ? `${Math.floor(abs / 60)}h${abs % 60 ? ` ${abs % 60}m` : ''}`
        : `${Math.round(abs / 1440)}d`
  return { exact, minutes, text: minutes < 0 ? `${span} overdue` : `due in ${span}` }
}

function validDeadline(deadline: string | null | undefined): deadline is string {
  return Boolean(deadline) && Number.isFinite(new Date(deadline as string).getTime())
}

// The deadline countdown chip: attention under three hours, failure once
// overdue, neutral otherwise. No deadline renders nothing.
export function DueChip({ deadline, className }: { deadline: string | null | undefined; className?: string }) {
  const now = useMinuteClock()
  if (!validDeadline(deadline)) return null
  const due = countdown(deadline, now)
  const tone = due.minutes < 0 ? 'overdue' : due.exact < URGENT_MINUTES ? 'soon' : 'later'
  return (
    <time
      data-due={tone}
      dateTime={deadline}
      title={fullTime(deadline)}
      className={cn(
        'inline-flex shrink-0 items-center rounded px-1.5 font-medium tabular-nums',
        tone === 'overdue'
          ? 'bg-failure-soft text-failure'
          : tone === 'soon'
            ? 'bg-attention-soft text-attention'
            : 'bg-surface text-muted',
        className,
      )}
    >
      {due.text}
    </time>
  )
}

// A decision is urgent when it unblocks other tasks or is due within three
// hours (an overdue one included).
export function isUrgent(item: InboxItem, now = Date.now()) {
  if ((item.next_action?.blocks?.length ?? 0) > 0) return true
  const deadline = item.deadline ?? item.next_action?.deadline
  return validDeadline(deadline) && countdown(deadline, now).exact < URGENT_MINUTES
}

// "14m", "3h", "2d" since the given time, or '' when it is unusable.
export function compactAge(value: string | undefined, now = Date.now()) {
  if (!value) return ''
  const at = new Date(value).getTime()
  if (!Number.isFinite(at) || at <= 0) return ''
  const minutes = Math.max(0, Math.round((now - at) / 60_000))
  if (minutes < 60) return `${minutes}m`
  if (minutes < 24 * 60) return `${Math.round(minutes / 60)}h`
  return `${Math.round(minutes / 1440)}d`
}

// The local time of day a deadline falls at: "11:26 AM".
export function timeOfDay(value: string) {
  return new Date(value).toLocaleTimeString('en', { hour: 'numeric', minute: '2-digit' })
}

// "Unblocks N" in the attention tone: deciding this frees N waiting tasks.
export function UnblocksMark({ count, className }: { count: number; className?: string }) {
  if (count <= 0) return null
  return (
    <span
      data-row-blocks
      className={cn(
        'inline-flex shrink-0 items-center rounded bg-attention-soft px-1.5 font-medium text-attention',
        className,
      )}
    >
      Unblocks {count}
    </span>
  )
}
