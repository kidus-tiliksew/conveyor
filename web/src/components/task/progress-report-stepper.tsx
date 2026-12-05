import { ChevronLeft, ChevronRight } from 'lucide-react'
import { createContext, type ReactNode, useContext, useEffect, useRef, useState } from 'react'
import { fetchTaskProgressReports } from '../../lib/api'
import type { TaskProgressReportPage, TaskProgressReportSummary } from '../../lib/types'
import { absoluteTime, cn } from '../../lib/utils'

// Previous and next report on a timeline entry that prints an order's progress
// report (req-operator-next-action AC-7.8; component-web-task-surfaces
// invariants 74 and 75). The entry opens on the closing report the summary
// names, else on the order's newest report, and both come from the bounded
// view, so opening sends no read. A press onto a report the entry does not
// hold reads one page of `GET /v1/tasks/{id}/progress-reports` at a time, and
// never reads `events`. The pages stay while the entry stays mounted, and no
// stream refresh discards them. The choice is not stored.

interface ProgressReportScope {
  workspace: string
  taskId: string
  reports?: Record<string, TaskProgressReportSummary>
}

const ProgressReportContext = createContext<ProgressReportScope | undefined>(undefined)

// The timeline provides the workspace, the task, and the bounded view's report
// counts to every entry it renders.
export const ProgressReportProvider = ProgressReportContext.Provider

// A report the entry knows: its time, its position from the order's first
// report, and its text after the entry's print rule (empty when nothing is
// left).
interface KnownReport {
  at: string
  position: number
  text: string
}

// The reports an entry read from pages or kept after a refresh, each at its
// fixed position. New reports arrive after the newest one, so a held position
// never changes, and two held reports one position apart are neighbours.
// `older` maps a report to the report directly older than it, or to null for
// the order's first report, only where a page proved it: from the page's
// `before` report through its rows. It sets where a read starts and never
// whether a press needs one.
interface HeldReports {
  reports: Map<string, KnownReport>
  older: Map<string, string | null>
}

type Direction = 'previous' | 'next'

type ReadStatus =
  | { kind: 'idle' }
  | { kind: 'loading' }
  | { kind: 'failed'; source: string; direction: Direction; before: string; message: string }

const emptyHeld = (): HeldReports => ({ reports: new Map(), older: new Map() })

export function ProgressReportStepper({
  slot,
  orderId,
  text,
  print,
  header,
  rowClassName,
  emptyClassName,
  children,
}: {
  // The place in the card that prints the report: the body, the progress
  // slot, an order's detail, a risk card, or a seat.
  slot: 'body' | 'progress' | 'detail' | 'risk' | 'seat'
  // The order whose reports the entry prints. Without a summary entry for it,
  // or with one report, the entry renders as it does without a stepper.
  orderId?: string
  // The order's newest report as the entry prints it today.
  text: string
  // The entry's own print rule, applied to every report it shows.
  print: (raw: string) => string | undefined
  // Shown above the text only when the entry has no stepper row.
  header?: ReactNode
  rowClassName?: string
  // The class of the line shown for a report with no text left after the
  // print rule; it defaults to the row's class.
  emptyClassName?: string
  children: (text: string) => ReactNode
}) {
  const scope = useContext(ProgressReportContext)
  const summary = orderId ? scope?.reports?.[orderId] : undefined
  if (!scope || !orderId || !summary || summary.total <= 1)
    return (
      <>
        {header}
        {children(text)}
      </>
    )
  // The key holds the workspace, the task, the order, and the slot, never the
  // newest report or the total. A task or workspace change remounts the
  // stepper, which aborts its read and discards its pages.
  return (
    <SteppedReports
      key={`${scope.workspace}:${scope.taskId}:${orderId}:${slot}`}
      workspace={scope.workspace}
      taskId={scope.taskId}
      orderId={orderId}
      summary={summary}
      text={text}
      print={print}
      rowClassName={rowClassName}
      emptyClassName={emptyClassName ?? rowClassName}
    >
      {children}
    </SteppedReports>
  )
}

function SteppedReports({
  workspace,
  taskId,
  orderId,
  summary,
  text,
  print,
  rowClassName,
  emptyClassName,
  children,
}: {
  workspace: string
  taskId: string
  orderId: string
  summary: TaskProgressReportSummary
  text: string
  print: (raw: string) => string | undefined
  rowClassName?: string
  emptyClassName?: string
  children: (text: string) => ReactNode
}) {
  const [shown, setShown] = useState(() => summary.closing?.event_id ?? summary.latest_event_id)
  const [held, setHeld] = useState<HeldReports>(emptyHeld)
  const [status, setStatus] = useState<ReadStatus>({ kind: 'idle' })
  // The newest and closing reports of the summary the entry saw last. A
  // refresh that moves either one, or drops the closing report, keeps the
  // report it named in the held reports with its own time and position, so
  // the entry still shows the report it shows and steps from it.
  const [anchors, setAnchors] = useState({
    newest: { id: summary.latest_event_id, at: summary.latest_at, total: summary.total, text },
    closing: summary.closing,
  })
  const { newest, closing: lastClosing } = anchors
  const newestMoved = newest.id !== summary.latest_event_id
  const closingMoved = lastClosing !== undefined && lastClosing.event_id !== summary.closing?.event_id
  if (newestMoved || closingMoved) {
    // A new report arrives after the newest one, so every held position stays
    // fixed, and the closing report keeps the position the summary gave it.
    setHeld((current) => {
      const outgoing: [string, KnownReport][] = []
      if (newestMoved) outgoing.push([newest.id, { at: newest.at, position: newest.total, text: newest.text }])
      if (closingMoved)
        outgoing.push([
          lastClosing.event_id,
          { at: lastClosing.at, position: lastClosing.position, text: print(lastClosing.text) ?? '' },
        ])
      const added = outgoing.filter(([id]) => !current.reports.has(id))
      if (added.length === 0) return current
      return { ...current, reports: new Map([...current.reports, ...added]) }
    })
    // Only an entry on the newest report of an order without a closing
    // report moves to the new newest report.
    if (newestMoved && !summary.closing && shown === newest.id) setShown(summary.latest_event_id)
  }
  if (
    newestMoved ||
    lastClosing !== summary.closing ||
    newest.text !== text ||
    newest.total !== summary.total ||
    newest.at !== summary.latest_at
  )
    setAnchors({
      newest: { id: summary.latest_event_id, at: summary.latest_at, total: summary.total, text },
      closing: summary.closing,
    })

  const known = (state: HeldReports, id: string, current = summary, latestText = text): KnownReport | undefined => {
    if (id === current.latest_event_id) return { at: current.latest_at, position: current.total, text: latestText }
    const closing = current.closing
    if (closing && id === closing.event_id)
      return { at: closing.at, position: closing.position, text: print(closing.text) ?? '' }
    return state.reports.get(id)
  }

  // The report the entry shows. A press steps from this same report, so the
  // card never shows one report while a step starts from another.
  const shownKnown = known(held, shown)
  const shownId = shownKnown ? shown : summary.latest_event_id
  const shownReport = shownKnown ?? known(held, summary.latest_event_id)!

  // The live values a read in flight compares against when it ends.
  const live = useRef({ shown: shownId, held, summary, text })
  live.current = { shown: shownId, held, summary, text }
  const generation = useRef(0)
  const controller = useRef<AbortController | undefined>(undefined)
  useEffect(
    () => () => {
      generation.current++
      controller.current?.abort()
    },
    [],
  )

  // The report the entry holds at a position: the newest report, the closing
  // report, or a report read from a page or kept after a refresh.
  const heldAt = (state: HeldReports, current: TaskProgressReportSummary, position: number) => {
    if (position === current.total) return current.latest_event_id
    if (current.closing?.position === position) return current.closing.event_id
    for (const [id, report] of state.reports) if (report.position === position) return id
    return undefined
  }

  // The neighbour of a report in one direction: the held report one position
  // lower or higher. This one rule covers every held report. undefined means
  // the entry does not hold it; null means there is none.
  const neighbour = (state: HeldReports, current: TaskProgressReportSummary, from: string, direction: Direction) => {
    const position = known(state, from, current)?.position
    if (position === undefined) return undefined
    const wanted = direction === 'previous' ? position - 1 : position + 1
    if (wanted < 1 || wanted > current.total) return null
    return heldAt(state, current, wanted)
  }

  // Where the next page starts, when the neighbour is not held: the oldest
  // report that pages proved linked to `from`. A press starts from the newest
  // report, so a first press, or a press after new reports left a gap, reads
  // from `latest_event_id`. A walk goes on from its own last page, and Retry
  // passes the page that failed. A report held only by its position never
  // starts a read. undefined means the proved chain reaches the first report.
  const chainTail = (state: HeldReports, current: TaskProgressReportSummary, from = current.latest_event_id) => {
    let id = from
    for (let step = 0; step <= current.total; step++) {
      if (known(state, id, current)?.position === 1) return undefined
      const older = state.older.get(id)
      if (older === undefined) return id
      if (older === null) return undefined
      id = older
    }
    return undefined
  }

  const merge = (
    state: HeldReports,
    current: TaskProgressReportSummary,
    before: string,
    page: TaskProgressReportPage,
  ) => {
    const reports = new Map(state.reports)
    const older = new Map(state.older)
    // A page lists the reports directly older than its `before` report, so
    // each row's position counts down from that report's position, and the
    // page proves the links from `before` through its rows.
    const base = known(state, before, current)?.position ?? 0
    let previous = before
    page.reports.forEach((report, index) => {
      older.set(previous, report.event_id)
      if (!reports.has(report.event_id) && report.event_id !== current.latest_event_id)
        reports.set(report.event_id, {
          at: report.at,
          position: known(state, report.event_id, current)?.position ?? base - 1 - index,
          text: print(report.text) ?? '',
        })
      previous = report.event_id
    })
    if (!page.has_older) older.set(previous, null)
    return { reports, older }
  }

  // One press is one step from the report shown at the press. It reads pages
  // from the newest report's tail, one page at a time, until the neighbour is
  // held, and moves only if the entry still shows that report when the read
  // ends. Retry passes the cursor of the page that failed, so it repeats no
  // page that succeeded, even when a newer report arrived in between.
  const step = async (direction: Direction, resumeFrom?: string) => {
    const source = live.current.shown
    const run = ++generation.current
    controller.current?.abort()
    const abort = new AbortController()
    controller.current = abort
    let state = live.current.held
    const settle = (target: string | null | undefined) => {
      if (run !== generation.current) return
      if (target && live.current.shown === source) setShown(target)
      setStatus({ kind: 'idle' })
    }
    let target = neighbour(state, live.current.summary, source, direction)
    if (target !== undefined) return settle(target)
    setStatus({ kind: 'loading' })
    let before = resumeFrom ?? chainTail(state, live.current.summary)
    try {
      for (let pages = 0; pages <= live.current.summary.total; pages++) {
        const current = live.current.summary
        if (before === undefined) break
        const cursor: string = before
        const page = await fetchTaskProgressReports(workspace, taskId, orderId, cursor, abort.signal)
        if (run !== generation.current) return
        // A refresh while the read ran may have moved the newest report, so
        // the page merges against the summary the read started from.
        state = merge(live.current.held, current, cursor, page)
        live.current.held = state
        // A refresh can add the earlier newest report in the same tick, so
        // the page merges into the latest held state.
        setHeld((latest) => merge(latest, current, cursor, page))
        target = neighbour(state, live.current.summary, source, direction)
        if (target !== undefined || page.reports.length === 0) break
        // The walk goes on from its own last page, so a refresh while it runs
        // does not start it again from the new newest report.
        before = chainTail(state, current, page.reports[page.reports.length - 1].event_id)
      }
      settle(target)
    } catch (error) {
      if (run !== generation.current) return
      setStatus({
        kind: 'failed',
        source,
        direction,
        before: before ?? '',
        message: error instanceof Error ? error.message : 'The report could not be loaded.',
      })
    }
  }

  const loading = status.kind === 'loading'
  // A failed step shows only while the entry shows the report it started from.
  const failure = status.kind === 'failed' && status.source === shownId ? status : undefined
  const atFirst = shownReport.position <= 1
  const atNewest = shownId === summary.latest_event_id
  return (
    <>
      <div className={cn('min-w-0', rowClassName)} data-progress-report-stepper>
        <div className="flex min-w-0 items-center gap-x-2">
          <p className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-2 text-[11px] text-muted">
            <span className="whitespace-nowrap font-medium" data-progress-report-position>
              Report {shownReport.position} of {summary.total}
            </span>
            <time className="whitespace-nowrap text-faint" dateTime={shownReport.at} data-progress-report-time>
              {absoluteTime(shownReport.at)}
            </time>
          </p>
          <span className="-my-2 -mr-2 flex shrink-0 items-center">
            <StepButton
              label="Previous report"
              disabled={loading || atFirst}
              onClick={() => {
                setStatus({ kind: 'idle' })
                void step('previous')
              }}
            >
              <ChevronLeft className="size-3.5" aria-hidden />
            </StepButton>
            <StepButton
              label="Next report"
              disabled={loading || atNewest}
              onClick={() => {
                setStatus({ kind: 'idle' })
                void step('next')
              }}
            >
              <ChevronRight className="size-3.5" aria-hidden />
            </StepButton>
          </span>
        </div>
        {loading && (
          <p role="status" className="mt-1 text-[11px] text-muted">
            Loading the report…
          </p>
        )}
        {failure && (
          <p role="alert" className="mt-1 flex flex-wrap items-center gap-x-2 text-[11px] text-attention">
            <span className="min-w-0 [overflow-wrap:anywhere]">The report could not be loaded: {failure.message}</span>
            <button
              type="button"
              className="rounded font-medium text-primary underline-offset-2 hover:underline focus-visible:outline focus-visible:outline-2 focus-visible:outline-primary"
              onClick={() => void step(failure.direction, failure.before)}
            >
              Retry
            </button>
          </p>
        )}
      </div>
      {shownReport.text ? (
        children(shownReport.text)
      ) : (
        <p className={cn('text-xs italic text-faint', emptyClassName)} data-progress-report-empty>
          This report has no text.
        </p>
      )}
    </>
  )
}

// A small, quiet mark: a 14 px chevron in a 20 px square, inside a 36 px tap
// area, in the faint text color until hover or keyboard focus.
function StepButton({
  label,
  disabled,
  onClick,
  children,
}: {
  label: string
  disabled: boolean
  onClick: () => void
  children: ReactNode
}) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      disabled={disabled}
      onClick={onClick}
      className="group inline-flex size-9 items-center justify-center rounded text-faint hover:text-foreground focus-visible:text-foreground focus-visible:outline-none disabled:cursor-default disabled:opacity-40 disabled:hover:text-faint"
      data-progress-report-step={label === 'Previous report' ? 'previous' : 'next'}
    >
      <span className="inline-flex size-5 items-center justify-center rounded group-focus-visible:ring-2 group-focus-visible:ring-primary">
        {children}
      </span>
    </button>
  )
}
