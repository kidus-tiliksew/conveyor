import { useQuery } from '@tanstack/react-query'
import { Rocket } from 'lucide-react'
import { type ReactNode, useEffect, useId, useMemo, useRef, useState } from 'react'
import { fetchEnvironments, fetchTaskLiveStatus } from '../../lib/api'
import { environmentsQueryKey, taskLiveStatusQueryKey } from '../../lib/query-keys'
import type { CrateEnvironmentLine, EnvironmentRow, LiveStatus, TaskEnvironmentStatus } from '../../lib/types'
import { absoluteTime, cn, relativeTime } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { withQuerySignal } from '../task/use-task-detail'
import { AnchoredPopover } from '../ui/anchored-popover'
import { Badge } from '../ui/badge'
import { EnvironmentPreviews } from './environment-previews'
import { LIVE_STATUS_REFRESH_MS, useLiveStatusRefresh } from './use-live-status-refresh'
import { WatcherState } from './watcher-state'

/**
 * The interval of the environment rows read: 60 seconds while its answer
 * shows a row, and no timer for an empty answer, so a page with nothing to
 * show sends no timed request (component-web-dashboard invariant 15;
 * `req-quiet-idle-runtime` REQ-1). TanStack Query stops an interval while the
 * tab is hidden, because no query sets `refetchIntervalInBackground`, and
 * stops it when the observer unmounts. The task live-status read and the
 * crate read use `useLiveStatusRefresh`, which adds the pending reads.
 */
export function liveStatusInterval(shown: number | undefined) {
  return shown ? LIVE_STATUS_REFRESH_MS : false
}

const statusLabels: Record<LiveStatus, string> = {
  live: 'Live',
  not_live_yet: 'Not live yet',
  no_longer_live: 'No longer live',
  unknown: 'Unknown',
}

function statusLabel(status: string) {
  return statusLabels[status as LiveStatus] ?? status.replaceAll('_', ' ')
}

function ServedTime({ value }: { value: string }) {
  return (
    <time dateTime={value} title={absoluteTime(value)}>
      {relativeTime(value)}
    </time>
  )
}

/**
 * A merged task's status in each relevant environment (req-production-feedback
 * AC-2.2, AC-3.2, AC-3.6; component-production-feedback invariant 22). Shared
 * task facts render it, so the sheet and the full page show the same lines. It
 * reads `GET /v1/tasks/{id}`, the task read that serves `environments`, and
 * the workspace's environment rows for each line's listening state, joined by
 * environment ID. Both reads need view_workspace. An empty or failed answer
 * renders nothing, so a workspace with no environment shows the page as before.
 * The lines are records to read: no delivery or gate control reads them
 * (req-production-feedback AC-11.1).
 *
 * The same read serves the preview links of a task in any state, so a task that
 * is not merged shows its links and no status line. Links alone start no timer.
 */
export function TaskLiveStatus({ taskId, merged }: { taskId: string; merged: boolean }) {
  const { workspace } = useWorkspaceSelection()
  const queryKey = taskLiveStatusQueryKey(workspace, taskId, merged)
  const statuses = useQuery({
    queryKey,
    queryFn: (context) => withQuerySignal(context, (signal) => fetchTaskLiveStatus(workspace, taskId, signal)),
    enabled: Boolean(workspace && taskId),
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  // Reading the update time re-renders the lines after each successful timed
  // read, so their relative times stay current even when the answer is
  // unchanged. A failed read keeps the last served lines.
  void statuses.dataUpdatedAt
  const lines = merged ? (statuses.data?.environments ?? []) : []
  // While the answer is pending, the read runs again after 10 seconds, at
  // most six times in a row, and otherwise every 60 seconds while a line
  // shows (component-production-feedback invariant 23).
  useLiveStatusRefresh({
    queryKey,
    shown: lines.length,
    pending: merged && statuses.data?.environments_pending === true,
    hasAnswer: statuses.data !== undefined,
    dataUpdatedAt: statuses.dataUpdatedAt,
    errorUpdatedAt: statuses.errorUpdatedAt,
    isFetching: statuses.isFetching,
    isPaused: statuses.isPaused,
    refetch: statuses.refetch,
  })
  const environments = useQuery({
    queryKey: environmentsQueryKey(workspace, false),
    queryFn: (context) => withQuerySignal(context, (signal) => fetchEnvironments(workspace, false, signal)),
    enabled: Boolean(workspace) && lines.length > 0,
    retry: false,
    refetchOnWindowFocus: false,
    refetchInterval: lines.length > 0 ? LIVE_STATUS_REFRESH_MS : false,
  })
  const rows = new Map((environments.data ?? []).map((row) => [row.id, row]))
  return (
    <>
      {lines.length > 0 && (
        <section aria-label="Live status" data-task-live-status className="mt-4">
          <h3 className="text-[11px] font-medium uppercase tracking-wide text-faint">Live status</h3>
          <ul className="mt-1.5 divide-y divide-border rounded-md border border-border">
            {lines.map((line) => (
              <TaskLiveLine key={line.environment.id} line={line} row={rows.get(line.environment.id)} />
            ))}
          </ul>
        </section>
      )}
      <EnvironmentPreviews previews={statuses.data?.environment_previews} className="mt-4" />
    </>
  )
}

function TaskLiveLine({ line, row }: { line: TaskEnvironmentStatus; row: EnvironmentRow | undefined }) {
  const services = line.services ?? []
  return (
    <li
      data-live-environment={line.environment.id}
      data-live-status={line.status}
      className="space-y-1 px-3 py-2 text-sm"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span className="min-w-0 truncate font-medium">{line.environment.name}</span>
        <Badge variant={line.status === 'live' ? 'positive' : 'default'}>{statusLabel(line.status)}</Badge>
      </div>
      <p className="text-xs leading-5 text-muted">
        {line.status === 'live' && (
          <>
            {services.length > 0 && <span>Runs in {services.join(', ')}. </span>}
            {line.live_since && (
              <span>
                Live since <ServedTime value={line.live_since} />.{' '}
              </span>
            )}
          </>
        )}
        {line.status === 'not_live_yet' && line.on_tracked_branch === true && (
          <span>A tracked branch has the merge. </span>
        )}
        {line.status === 'not_live_yet' && line.on_tracked_branch === false && (
          <span>No tracked branch has the merge yet. </span>
        )}
        {line.status === 'no_longer_live' && <span>A past deploy had this task. No service runs it now. </span>}
        {line.status === 'unknown' && <span>The repository history does not have the merge commit. </span>}
        {line.as_of && (
          <span data-live-as-of>
            As of <ServedTime value={line.as_of} />.
          </span>
        )}
      </p>
      {/* Only an explicit false says that no watcher is listening. A row
          without a listening state shows nothing (req-production-feedback
          AC-2.2). */}
      {row?.listening === false && (
        <WatcherState listening={false} lastSignalAt={row.last_signal_at} className="text-xs" />
      )}
    </li>
  )
}

// The served counts of a crate line as one sentence. The noun is singular for
// one merged task and the verb is singular for one live task.
function liveCountSentence(live: number, merged: number) {
  return `${live} of ${merged} merged ${merged === 1 ? 'task' : 'tasks'} ${live === 1 ? 'is' : 'are'} live.`
}

function openReportsText(count: number) {
  return `${count} open ${count === 1 ? 'report' : 'reports'}`
}

// Only a boolean is a listening state. A line whose answer carries none shows
// no listening state in its entry or its details (component-production-feedback
// invariant 22).
function listeningOf(line: CrateEnvironmentLine) {
  return typeof line.listening === 'boolean' ? line.listening : undefined
}

// Whether an entry states a fact that needs a person: no watcher is listening,
// or the environment has open reports (DEC-154(2)).
function needsAttention(line: CrateEnvironmentLine) {
  return listeningOf(line) === false || (line.open_report_count ?? 0) > 0
}

// Two served times name the same instant. The strings can differ in format,
// so the parsed times are compared.
function sameInstant(a: string | null, b: string | null) {
  if (!a || !b) return false
  const left = Date.parse(a)
  return !Number.isNaN(left) && left === Date.parse(b)
}

/**
 * The crate's live status in its page header: one entry per served line
 * (req-production-feedback AC-2.2, AC-3.4, AC-3.6, AC-6.2;
 * component-production-feedback invariants 17, 18, and 22; DEC-154). Entries
 * that state no watcher or open reports come first, and the others follow,
 * each group in served order. An entry shows the environment, its counts, and
 * in words each fact that needs a person. Its details open on demand. It
 * prints only served values. An empty list renders nothing.
 */
export function CrateLiveEntries({ lines }: { lines: CrateEnvironmentLine[] }) {
  const [openId, setOpenId] = useState<string | null>(null)
  const triggers = useRef(new Map<string, HTMLButtonElement>())
  const activeTrigger = useRef<HTMLButtonElement | null>(null)
  const panelPrefix = useId()
  const ordered = useMemo(() => {
    const first: CrateEnvironmentLine[] = []
    const rest: CrateEnvironmentLine[] = []
    for (const line of lines) (needsAttention(line) ? first : rest).push(line)
    return [...first, ...rest]
  }, [lines])
  // A refresh that drops the open entry's line closes its details.
  const open = ordered.find((line) => line.environment.id === openId)
  useEffect(() => {
    if (openId !== null && !open) setOpenId(null)
  }, [openId, open])
  if (ordered.length === 0) return null
  activeTrigger.current = open ? (triggers.current.get(open.environment.id) ?? null) : null
  const panelId = (id: string) => `${panelPrefix}-${id}`
  return (
    <section aria-label="Live status" data-crate-live-status className="-mx-1 -my-1 overflow-x-auto px-1 py-1">
      <ul className="flex w-max min-w-full items-center gap-1.5 lg:justify-end">
        {ordered.map((line) => {
          const id = line.environment.id
          return (
            <li key={id} className="shrink-0">
              <CrateLiveEntry
                line={line}
                expanded={openId === id}
                controls={panelId(id)}
                buttonRef={(element) => {
                  if (element) triggers.current.set(id, element)
                  else triggers.current.delete(id)
                }}
                onToggle={() => {
                  if (openId === id) {
                    setOpenId(null)
                    triggers.current.get(id)?.focus({ preventScroll: true })
                  } else setOpenId(id)
                }}
              />
            </li>
          )
        })}
      </ul>
      {open && (
        <AnchoredPopover
          key={open.environment.id}
          id={panelId(open.environment.id)}
          label={`Live status in ${open.environment.name}`}
          trigger={activeTrigger}
          onClose={() => setOpenId((current) => (current === open.environment.id ? null : current))}
        >
          <CrateLiveDetails line={open} />
        </AnchoredPopover>
      )}
    </section>
  )
}

function CrateLiveEntry({
  line,
  expanded,
  controls,
  buttonRef,
  onToggle,
}: {
  line: CrateEnvironmentLine
  expanded: boolean
  controls: string
  buttonRef: (element: HTMLButtonElement | null) => void
  onToggle: () => void
}) {
  const listening = listeningOf(line)
  const reports = line.open_report_count ?? 0
  const attention = needsAttention(line)
  const label = [
    `${line.environment.name}.`,
    liveCountSentence(line.live_task_count, line.merged_task_count),
    listening === true && 'A watcher is listening.',
    listening === false && 'No watcher is listening.',
    reports > 0 && `${openReportsText(reports)}.`,
  ]
    .filter(Boolean)
    .join(' ')
  return (
    <button
      ref={buttonRef}
      type="button"
      data-crate-live-environment={line.environment.id}
      aria-label={label}
      aria-expanded={expanded}
      aria-controls={controls}
      onClick={onToggle}
      className={cn(
        'inline-flex h-7 items-center gap-1 whitespace-nowrap rounded-full border px-2 text-xs transition-colors focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary',
        attention
          ? 'border-attention/40 bg-attention-soft hover:border-attention/70'
          : 'border-border bg-card hover:bg-raised',
        expanded && !attention && 'bg-raised',
      )}
    >
      <LiveRing live={line.live_task_count} merged={line.merged_task_count} />
      <span className="max-w-[12rem] truncate font-semibold">{line.environment.name}</span>
      <span data-crate-live-counts className="tabular-nums text-muted">
        {line.live_task_count}/{line.merged_task_count} live
      </span>
      {listening === true && (
        <span aria-hidden data-watcher-state="listening" className="size-1.5 shrink-0 rounded-full bg-positive" />
      )}
      {listening === false && (
        <span data-watcher-state="not-listening" className="font-medium text-attention">
          No watcher
        </span>
      )}
      {reports > 0 && (
        <span data-crate-live-reports className="font-medium text-attention">
          {openReportsText(reports)}
        </span>
      )}
    </button>
  )
}

// A small ring that fills to the share of merged tasks that are live. It is
// decoration: the counts beside it state the same fact. It takes the positive
// colour only when every merged task is live, and a zero count draws an empty
// ring.
function LiveRing({ live, merged }: { live: number; merged: number }) {
  const radius = 5
  const circumference = 2 * Math.PI * radius
  const share = merged > 0 ? Math.min(1, Math.max(0, live / merged)) : 0
  const allLive = merged > 0 && live === merged
  return (
    <svg
      aria-hidden="true"
      data-live-ring
      viewBox="0 0 14 14"
      className={cn('size-3.5 shrink-0 -rotate-90', allLive ? 'text-positive' : 'text-muted')}
    >
      <circle cx="7" cy="7" r={radius} fill="none" stroke="currentColor" strokeOpacity={0.25} strokeWidth="2" />
      {share > 0 && (
        <circle
          cx="7"
          cy="7"
          r={radius}
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeDasharray={`${share * circumference} ${circumference}`}
        />
      )}
    </svg>
  )
}

/**
 * The details of one crate entry: its counts, the newest live time, the
 * watcher and its last signal, and the open reports (req-production-feedback
 * AC-2.2, AC-3.4, AC-6.2). The as-of time shows once: it is left out when the
 * line carries a listening state and the last signal is the same instant,
 * because the Last signal row shows that time. With a listening state it is
 * the time of the newest GitHub deployment report, and without one it is
 * labelled "As of" (AC-3.6; component-production-feedback invariant 17;
 * DEC-154(3)).
 */
function CrateLiveDetails({ line }: { line: CrateEnvironmentLine }) {
  const listening = listeningOf(line)
  const reports = line.open_report_count ?? 0
  const asOf = line.as_of
  const showAsOf = Boolean(asOf) && !(listening !== undefined && sameInstant(asOf, line.last_signal_at))
  return (
    <>
      <p className="truncate font-semibold">{line.environment.name}</p>
      <dl
        data-crate-live-details={line.environment.id}
        className="mt-2 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1.5 text-xs leading-5"
      >
        <DetailRow label="Live" name="live">
          {liveCountSentence(line.live_task_count, line.merged_task_count)}
        </DetailRow>
        <DetailRow label="Newest" name="newest">
          {line.newest_live_at ? (
            <>
              Newest went live <ServedTime value={line.newest_live_at} />.
            </>
          ) : (
            'No task is live here yet.'
          )}
        </DetailRow>
        {listening !== undefined && (
          <>
            <DetailRow label="Watcher" name="watcher" attention={!listening}>
              {listening ? 'A watcher is listening.' : 'No watcher is listening.'}
            </DetailRow>
            <DetailRow label="Last signal" name="last-signal">
              {line.last_signal_at ? <ServedTime value={line.last_signal_at} /> : 'No signal has arrived.'}
            </DetailRow>
          </>
        )}
        <DetailRow label="Reports" name="reports" attention={reports > 0}>
          {reports > 0 ? `${openReportsText(reports)}.` : 'No open reports.'}
        </DetailRow>
        {showAsOf && asOf && (
          <DetailRow label={listening !== undefined ? 'Deployment report' : 'As of'} name="as-of" asOf>
            <ServedTime value={asOf} />
          </DetailRow>
        )}
      </dl>
    </>
  )
}

function DetailRow({
  label,
  name,
  attention = false,
  asOf = false,
  children,
}: {
  label: string
  name: string
  attention?: boolean
  asOf?: boolean
  children: ReactNode
}) {
  return (
    <div data-crate-live-detail={name} data-live-as-of={asOf ? '' : undefined} className="contents">
      <dt className="text-faint">{label}</dt>
      <dd className={attention ? 'text-attention' : 'text-foreground'}>{children}</dd>
    </div>
  )
}

/**
 * Where a merged crate member is live, from the served `live_in`
 * (req-production-feedback AC-3.4). The crate page shows it only when the crate
 * has environment lines, so a workspace with no environment adds nothing.
 */
export function LiveIn({ names, className }: { names: string[]; className?: string }) {
  return (
    <span data-task-live-in className={cn('flex min-w-0 items-center gap-1', className)}>
      <Rocket aria-hidden className="size-3 shrink-0" />
      <span className="min-w-0 truncate">
        {names.length > 0 ? `Live in ${names.join(', ')}` : 'Not live in an environment'}
      </span>
    </span>
  )
}
