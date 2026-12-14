import type { InfiniteData, UseInfiniteQueryResult, UseQueryResult } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { Archive, MessageSquare, Pencil } from 'lucide-react'
import { type ForumThreadFilters, type ForumThreadPage, forumRefusal, mergeById, pagingProgress } from '../../lib/forum'
import type { ForumSubforum, ForumThreadState } from '../../lib/types'
import { cn } from '../../lib/utils'
import { type ForumSearch, useForumAccess } from '../../pages/forum'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { SegmentedControl } from '../ui/segmented-control'
import { Skeleton } from '../ui/skeleton'
import { RefusalFields } from './composer'
import { RelativeTime, stateLabels } from './thread-detail'

// The sub-forum rail: All, then the active sub-forums in creation order as
// the server returns them (component-forum invariant 2). Operators edit or
// archive a sub-forum here.
export function SubforumRail({
  subforums,
  selected,
  search,
  onEdit,
  onArchive,
}: {
  subforums: UseQueryResult<ForumSubforum[]>
  selected?: string
  search: ForumSearch
  onEdit?: (subforum: ForumSubforum) => void
  onArchive?: (subforum: ForumSubforum) => void
}) {
  const { scope } = useForumAccess()
  const entries = subforums.data ?? []
  const item = (id: string | undefined, label: string, subforum?: ForumSubforum) => {
    const active = (selected ?? '') === (id ?? '')
    return (
      <li key={id ?? 'all'} className="flex min-w-0 items-center gap-0.5">
        <Link
          to="/w/$workspaceId/forum"
          params={{ workspaceId: scope.workspace }}
          search={{ ...search, subforum: id }}
          aria-current={active ? 'page' : undefined}
          className={cn(
            'min-w-0 flex-1 truncate rounded-md px-2 py-1.5 text-sm transition-colors pointer-coarse:py-2.5',
            active ? 'bg-raised font-medium text-foreground' : 'text-muted hover:bg-raised/60 hover:text-foreground',
          )}
        >
          {label}
        </Link>
        {subforum && onEdit && (
          <Button variant="ghost" size="icon" aria-label={`Edit ${subforum.name}`} onClick={() => onEdit(subforum)}>
            <Pencil aria-hidden="true" />
          </Button>
        )}
        {subforum && onArchive && (
          <Button
            variant="ghost"
            size="icon"
            aria-label={`Archive ${subforum.name}`}
            onClick={() => onArchive(subforum)}
          >
            <Archive aria-hidden="true" />
          </Button>
        )}
      </li>
    )
  }
  return (
    <nav
      aria-label="Sub-forums"
      className="min-w-0 shrink-0 border-b border-border p-2 lg:w-52 lg:overflow-y-auto lg:border-b-0 lg:border-r"
    >
      {subforums.isPending ? (
        <div className="space-y-1.5 p-1">
          <Skeleton className="h-6 w-full" />
          <Skeleton className="h-6 w-4/5" />
        </div>
      ) : subforums.isError && entries.length === 0 ? (
        <div role="alert" className="space-y-2 p-2 text-sm">
          <p className="text-muted">{forumRefusal(subforums.error).message}</p>
          <Button variant="secondary" size="sm" onClick={() => void subforums.refetch()}>
            Try again
          </Button>
        </div>
      ) : (
        <>
          {/* Thread list state: "any | failure | Show message and retry. Keep
              only same-key prior rows, marked stale", for the rail too. */}
          {subforums.isError && (
            <div role="alert" className="flex flex-wrap items-center gap-2 px-1 pb-2 text-xs">
              <span className="text-muted">This list may be out of date. {forumRefusal(subforums.error).message}</span>
              <Button variant="ghost" size="sm" onClick={() => void subforums.refetch()}>
                Refresh
              </Button>
            </div>
          )}
          <ul className="space-y-px">
            {item(undefined, 'All sub-forums')}
            {entries.map((subforum) => item(subforum.id, subforum.name, subforum))}
          </ul>
        </>
      )}
    </nav>
  )
}

const stateOptions: { value: ForumThreadState | 'all'; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'open', label: 'Open' },
  { value: 'resolved', label: 'Resolved' },
  { value: 'archived', label: 'Archived' },
]

// The thread list with its server filters: a filter change reads the list
// again from offset 0 under a new key and never filters a cached page
// (component-forum v2, Paging).
export function ThreadList({
  threads,
  subforums,
  filters,
  selectedThreadId,
  search,
}: {
  threads: UseInfiniteQueryResult<InfiniteData<ForumThreadPage, unknown>>
  subforums: ForumSubforum[]
  filters: ForumThreadFilters
  selectedThreadId?: string
  search: ForumSearch
}) {
  const { scope } = useForumAccess()
  const navigate = useNavigate()
  const names = new Map(subforums.map((subforum) => [subforum.id, subforum.name]))
  const rows = mergeById((threads.data?.pages ?? []).map((page) => page.threads))
  const paging = pagingProgress(
    (threads.data?.pages ?? []).map((page) => ({ page: page.page, offset: page.offset, rows: page.threads })),
  )
  const setSearch = (next: ForumSearch) =>
    void navigate({
      to: selectedThreadId ? '/w/$workspaceId/forum/$threadId' : '/w/$workspaceId/forum',
      params: { workspaceId: scope.workspace, threadId: selectedThreadId },
      search: { ...search, ...next },
      replace: true,
    })
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex flex-wrap items-center gap-2 border-b border-border px-3 py-2">
        <SegmentedControl
          label="Thread state"
          options={stateOptions}
          value={filters.state ?? 'all'}
          onChange={(value) => setSearch({ threadState: value === 'all' ? undefined : value })}
        />
        <label className="flex items-center gap-1.5 text-xs text-muted">
          <input
            type="checkbox"
            checked={filters.unreadOnly === true}
            onChange={(event) => setSearch({ unread: event.target.checked ? true : undefined })}
          />
          Unread only
        </label>
      </div>
      <div className="min-h-0 flex-1 lg:overflow-y-auto">
        {threads.isPending ? (
          <div className="space-y-2 p-3" aria-busy="true">
            <Skeleton className="h-12 w-full" />
            <Skeleton className="h-12 w-full" />
          </div>
        ) : threads.isError && rows.length === 0 ? (
          <div role="alert" className="space-y-2 p-4 text-sm">
            <p className="font-medium">Conveyor could not read the threads.</p>
            <p className="text-muted">{forumRefusal(threads.error).message}</p>
            {/* A refused filter names each field (GET F/threads: V for filters). */}
            <RefusalFields refusal={forumRefusal(threads.error)} />
            <Button variant="secondary" size="sm" onClick={() => void threads.refetch()}>
              Try again
            </Button>
          </div>
        ) : rows.length === 0 && paging.incomplete ? (
          // An empty page that does not end the list offers Refresh, never
          // the empty message (plan "Layout and interaction": stop on empty
          // pages or invalid headers and offer refresh).
          <div className="p-3">
            <Button
              variant="secondary"
              size="sm"
              className="w-full"
              disabled={threads.isFetching}
              onClick={() => void threads.refetch()}
            >
              Refresh
            </Button>
          </div>
        ) : rows.length === 0 ? (
          <div className="p-6 text-center text-sm text-muted">
            <MessageSquare aria-hidden="true" className="mx-auto mb-2 size-5 text-faint" />
            {filters.unreadOnly || filters.state || filters.subforumId
              ? 'No threads match these filters.'
              : 'No threads yet. Start one to begin a discussion.'}
          </div>
        ) : (
          <>
            {threads.isError && (
              <div
                role="alert"
                className="flex flex-wrap items-center gap-2 border-b border-border bg-surface px-3 py-2 text-xs"
              >
                <span className="text-muted">This list may be out of date. {forumRefusal(threads.error).message}</span>
                <RefusalFields refusal={forumRefusal(threads.error)} />
                <Button variant="ghost" size="sm" onClick={() => void threads.refetch()}>
                  Refresh
                </Button>
              </div>
            )}
            <ul aria-label="Threads" className="divide-y divide-border">
              {rows.map((thread) => {
                const selected = thread.id === selectedThreadId
                return (
                  <li key={thread.id}>
                    <Link
                      to="/w/$workspaceId/forum/$threadId"
                      params={{ workspaceId: scope.workspace, threadId: thread.id }}
                      search={search}
                      aria-current={selected ? 'page' : undefined}
                      className={cn(
                        'block min-w-0 px-3 py-2.5 transition-colors hover:bg-raised/50',
                        selected && 'bg-raised',
                      )}
                    >
                      <span className="flex min-w-0 items-start gap-2">
                        {thread.has_unread === true ? (
                          <span className="mt-1.5 size-2 shrink-0 rounded-full bg-primary">
                            <span className="sr-only">Unread</span>
                          </span>
                        ) : (
                          <span className="mt-1.5 size-2 shrink-0" aria-hidden="true" />
                        )}
                        <span
                          className={cn(
                            'min-w-0 flex-1 text-sm [overflow-wrap:anywhere]',
                            thread.has_unread ? 'font-semibold' : 'font-medium',
                          )}
                        >
                          {thread.title}
                        </span>
                      </span>
                      <span className="mt-1 flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 pl-4 text-xs text-faint">
                        <span className="min-w-0 [overflow-wrap:anywhere]">
                          {names.get(thread.subforum_id) ?? 'Archived sub-forum'}
                        </span>
                        {thread.state !== 'open' && <Badge variant="outline">{stateLabels[thread.state]}</Badge>}
                        <span>
                          {thread.comment_count} {thread.comment_count === 1 ? 'comment' : 'comments'}
                        </span>
                        <RelativeTime value={thread.last_activity_at} />
                      </span>
                    </Link>
                  </li>
                )
              })}
            </ul>
            {paging.incomplete && (
              <div className="p-3">
                <Button
                  variant="secondary"
                  size="sm"
                  className="w-full"
                  disabled={threads.isFetching}
                  onClick={() => void threads.refetch()}
                >
                  Refresh
                </Button>
              </div>
            )}
            {threads.hasNextPage && (
              <div className="p-3">
                <Button
                  variant="secondary"
                  size="sm"
                  className="w-full"
                  // Never while any read of the list is out: a next page asked
                  // for during a refresh would cancel it and append to the old
                  // pages (Thread list state: refetch current filters on a
                  // notice; component-web-dashboard invariants 16 and 17).
                  disabled={threads.isFetching}
                  onClick={() => void threads.fetchNextPage({ cancelRefetch: false })}
                >
                  {threads.isFetchingNextPage ? 'Loading…' : 'Show more threads'}
                </Button>
              </div>
            )}
          </>
        )}
      </div>
    </div>
  )
}
