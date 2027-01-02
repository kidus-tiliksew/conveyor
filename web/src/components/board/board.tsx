import { Link, useNavigate, useParams, useSearch } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { lazy, Suspense, useCallback, useEffect, useState } from 'react'
import { stageGroups } from '../../lib/contracts'
import { cn } from '../../lib/utils'
import { useBoardLanes, useWorkspaceCapability } from '../app-shell'
import { MCPSetup } from '../mcp/mcp-setup-dialog'
import { TaskCreateSheet } from '../task/task-create-sheet'
import {
  boardDefaultTaskFilter,
  type TaskFilterState,
  TaskFilters,
  taskFilterParams,
  taskFilterRangeError,
  useTaskFilters,
} from '../task/task-filters'
import { Button } from '../ui/button'
import { ErrorState } from '../ui/error-state'
import { PageHeader } from '../ui/page-header'
import { Skeleton } from '../ui/skeleton'
import { EmptyRepositoryNotice } from '../workspace/empty-repository-notice'
import { BoardColumn } from './board-column'
import { type BoardSearch, boardSearchFilter } from './board-search'
import { BoardToolbar } from './board-toolbar'
import { startLayoutWorker } from './map/layout-worker'
import { useColdSheetHold } from './use-cold-sheet-hold'

// The map's graph libraries load with the view, never with the Board (DEC-76).
// Asking for the map's chunk also starts the ELK worker, so it compiles while
// the chunk and the map's read load (req-board-map AC-3.2).
const BoardMap = lazy(() => {
  startLayoutWorker()
  return import('./map/board-map').then((module) => ({ default: module.BoardMap }))
})

// The Board: kanban columns or the map of the same workspace, and no list
// view (REQ-6, AC-6.1; req-board-map), with task intake over either. The view,
// intake, and any arriving kanban filter live in the address so a reload or a
// shared link lands on the same view.
export function Board() {
  const search = useSearch({ strict: false }) as BoardSearch
  // Intake follows its own capability (DEC-60); the server checks it again.
  const canCreateTasks = useWorkspaceCapability('create_tasks')
  const map = search.view === 'map'
  return (
    <div className="flex h-full flex-col">
      <PageHeader title="Tasks">
        <MCPSetup iconOnly />
        {canCreateTasks && (
          <Link to="." search={(prev: BoardSearch) => ({ ...prev, create: true as const })}>
            <Button size="sm" tabIndex={-1}>
              <Plus />
              New task
            </Button>
          </Link>
        )}
      </PageHeader>
      <div className="mx-4 lg:mx-6">
        <EmptyRepositoryNotice />
      </div>
      {map ? (
        <Suspense
          fallback={
            <>
              <BoardToolbar />
              <Skeleton className="m-6 h-96" />
            </>
          }
        >
          <BoardMap />
        </Suspense>
      ) : (
        <Kanban />
      )}
      {search.create && canCreateTasks && <TaskCreateSheet />}
    </div>
  )
}

// Which edges of the lane scroller hide more lanes, so a quiet fade can say so.
// The returned ref follows the mounted scroller, so lanes that mount again
// after a failed first read and Retry drive the fades too.
function useLaneFades() {
  const [scroller, setScroller] = useState<HTMLElement | null>(null)
  const [state, setState] = useState({ fadeStart: false, fadeEnd: false })
  const measure = useCallback(() => {
    if (!scroller) return
    const fadeStart = scroller.scrollLeft > 1
    const fadeEnd = scroller.scrollLeft + scroller.clientWidth < scroller.scrollWidth - 1
    setState((prev) => (prev.fadeStart === fadeStart && prev.fadeEnd === fadeEnd ? prev : { fadeStart, fadeEnd }))
  }, [scroller])
  useEffect(() => {
    if (!scroller) return
    measure()
    let frame = 0
    const schedule = () => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(measure)
    }
    scroller.addEventListener('scroll', schedule, { passive: true })
    const observer = new ResizeObserver(schedule)
    observer.observe(scroller)
    return () => {
      cancelAnimationFrame(frame)
      scroller.removeEventListener('scroll', schedule)
      observer.disconnect()
    }
  }, [measure, scroller])
  return { ...state, measure, ref: setScroller }
}

// The kanban view: the distribution of work across stages is the factory's
// health made visible. Read-only on purpose — tasks move between columns via
// the pipeline, never by hand.
function Kanban() {
  // The board opens on the last month of activity and remembers whatever the
  // operator changes it to, per workspace (AC-6.13).
  const [filter, setFilter] = useTaskFilters('board', boardDefaultTaskFilter)
  // A filter named in the address, such as a redirected /tasks link carries,
  // wins on arrival and then leaves the address, so the saved filter stays the
  // one source of truth (AC-6.3). No read is sent for the replaced filter.
  const navigate = useNavigate()
  const search = useSearch({ strict: false }) as BoardSearch
  const arrival = boardSearchFilter(search)
  const arrivalKey = arrival ? JSON.stringify(arrival) : ''
  useEffect(() => {
    if (!arrivalKey) return
    setFilter(JSON.parse(arrivalKey) as TaskFilterState)
    void navigate({
      to: '.',
      replace: true,
      search: (prev: BoardSearch) => ({ view: prev.view, create: prev.create }),
    })
  }, [arrivalKey, setFilter, navigate])
  const params = taskFilterParams(filter)
  const filterKey = JSON.stringify(params)
  // A range no task can satisfy is a half-typed date; the filter says so in
  // place rather than emptying the board behind a request the server refuses.
  const rangeError = taskFilterRangeError(filter)
  // A link that opens a task sheet over this Board loads the task first.
  const held = useColdSheetHold()
  const board = useBoardLanes(params, !rangeError && !arrivalKey, held)
  const { data, isFetching, error, refetch } = board
  // With nothing loaded, empty lanes would claim the board has no work.
  const loadFailed = error != null && !data
  const filtered = filterKey !== JSON.stringify(taskFilterParams(boardDefaultTaskFilter))
  // Highlight the card whose sheet is open (child route /tasks/$taskId).
  const { taskId: selectedId } = useParams({ strict: false }) as { taskId?: string }

  const { fadeStart, fadeEnd, measure, ref: scroller } = useLaneFades()
  // The lanes mount with the first read.
  useEffect(measure, [data === undefined, measure])

  return (
    <>
      <BoardToolbar>
        <TaskFilters
          value={filter}
          onChange={setFilter}
          fallback={boardDefaultTaskFilter}
          className="min-w-0 flex-1"
          iconOnly
          selection={arrival ?? filter}
        />
      </BoardToolbar>
      {error != null && !loadFailed && (
        <p role="alert" className="mx-4 mt-4 rounded-lg lg:mx-6 bg-failure-soft p-3 text-sm text-failure">
          Could not update tasks. You still see the last update.
        </p>
      )}
      {loadFailed ? (
        <ErrorState title="Could not load tasks" error={error} onRetry={() => void refetch()} retrying={isFetching} />
      ) : (
        <div className="relative flex min-h-0 flex-1">
          <section
            ref={scroller}
            aria-label="Task columns"
            className="relative flex min-h-0 min-w-0 flex-1 gap-3 overflow-x-auto px-4 py-4 lg:px-6"
          >
            {!data
              ? stageGroups.map(({ key }) => <Skeleton key={key} className="h-full w-72 shrink-0 rounded-xl" />)
              : stageGroups.map(({ key, label }) => (
                  <BoardColumn
                    key={key}
                    groupKey={key}
                    label={label}
                    lane={data.lanes[key]}
                    selectedId={selectedId}
                    filtered={filtered}
                    canPage={board.canPage}
                    loading={board.laneLoading(key)}
                    failed={board.laneFailed(key)}
                    onShowMore={() => board.showMore(key)}
                  />
                ))}
          </section>
          {/* A quiet sign that more lanes sit past the edge. */}
          <span
            aria-hidden
            data-lane-fade="start"
            className={cn(
              'pointer-events-none absolute inset-y-0 left-0 w-10 bg-gradient-to-r from-background to-transparent transition-opacity duration-150',
              fadeStart ? 'opacity-100' : 'opacity-0',
            )}
          />
          <span
            aria-hidden
            data-lane-fade="end"
            className={cn(
              'pointer-events-none absolute inset-y-0 right-0 w-14 bg-gradient-to-l from-background to-transparent transition-opacity duration-150',
              fadeEnd ? 'opacity-100' : 'opacity-0',
            )}
          />
        </div>
      )}
    </>
  )
}
