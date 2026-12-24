import { Link } from '@tanstack/react-router'
import {
  Archive,
  Code2,
  FileText,
  GitMerge,
  GitPullRequest,
  ListFilter,
  type LucideIcon,
  ShieldCheck,
} from 'lucide-react'
import { useEffect, useRef } from 'react'
import type { GroupKey } from '../../lib/contracts'
import { cn } from '../../lib/utils'
import { useWorkspaceSelection } from '../app-shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import type { BoardLane } from './board-lanes'
import { TaskCard } from './task-card'

// Neutral column identity: position and icon carry the stage; color is
// reserved for state (attention/positive) per the visual-economy rule.
const groupIcons: Record<GroupKey, LucideIcon> = {
  triage: ListFilter,
  spec: FileText,
  implement: Code2,
  review: GitPullRequest,
  verify: ShieldCheck,
  merge: GitMerge,
  done: Archive,
}

// What the last Show more did, for a screen reader.
function addedStatus(label: string, { ids, loaded, total }: NonNullable<BoardLane['added']>) {
  if (ids.length === 0) return `${label}: no more tasks.`
  return `${label}: ${ids.length} more ${ids.length === 1 ? 'task' : 'tasks'}. ${loaded} of ${total} tasks shown.`
}

export function BoardColumn({
  groupKey,
  label,
  lane,
  selectedId,
  filtered = false,
  canPage,
  loading,
  failed,
  onShowMore,
}: {
  groupKey: GroupKey
  label: string
  lane: BoardLane
  selectedId?: string
  // A filter or search narrows the board, so an empty lane may hold work.
  filtered?: boolean
  // False while the columns on screen belong to the previous filter.
  canPage: boolean
  loading: boolean
  failed: boolean
  onShowMore: () => void
}) {
  const { workspace } = useWorkspaceSelection()
  const Icon = groupIcons[groupKey]
  const { items, total, added } = lane
  // The loaded items in this column waiting on an operator, by the server's
  // actor; they are decided in the Inbox, so the count links there.
  const operator = items.filter((item) => item.next_action?.actor === 'operator').length
  const remaining = total - items.length
  const hasMore = remaining > 0
  // The header shows the full count, so the badge says when it covers less.
  const partial = hasMore
    ? `${operator} of the ${items.length} tasks shown ${operator === 1 ? 'waits' : 'wait'} for a person. Open the Inbox.`
    : undefined

  const section = useRef<HTMLElement>(null)
  const heading = useRef<HTMLHeadingElement>(null)
  // Whether the focus is on Show more. A button that leaves the page with the
  // focus sends no blur, so this stays true for the move below.
  const buttonFocused = useRef(false)
  // The focus goes to the first new card. When no card arrives and the button
  // leaves the page, it goes to the heading. A refresh can also complete the
  // column and remove the button, with or without a press that still waits.
  useEffect(() => {
    if (!buttonFocused.current) return
    if (!hasMore) buttonFocused.current = false
    const first = added?.ids[0]
    if (first !== undefined) {
      section.current?.querySelector<HTMLElement>(`[data-board-task="${CSS.escape(first)}"] a`)?.focus()
    } else if (!hasMore) {
      heading.current?.focus()
    }
  }, [added, hasMore])

  // Every stage keeps the same lane width as work moves or filters change
  // which columns are populated. The shared flex rule fills spare row width
  // evenly and preserves horizontal scrolling once all seven lanes no longer
  // fit.
  const idle = total === 0 && items.length === 0
  return (
    <section
      ref={section}
      aria-label={label}
      data-lane={groupKey}
      className={cn('flex h-full min-w-72 flex-[3_1_18rem] flex-col rounded-lg', idle ? 'bg-surface/50' : 'bg-surface')}
    >
      <header className="flex h-10 shrink-0 items-center gap-2 px-3">
        <Icon className="size-3.5 shrink-0 text-faint" />
        <h2 ref={heading} tabIndex={-1} className="truncate text-xs font-medium text-muted">
          {label}
        </h2>
        <span data-lane-total className="text-xs tabular-nums text-faint">
          {total}
        </span>
        {operator > 0 && (
          <Link
            to="/w/$workspaceId/inbox"
            params={{ workspaceId: workspace }}
            className="ml-auto"
            aria-label={partial ?? `${operator} waiting on an operator — open the Inbox`}
            title={partial}
            data-operator-count
          >
            <Badge variant="attention">{operator}</Badge>
          </Link>
        )}
      </header>
      <p role="status" className="sr-only">
        {added && addedStatus(label, added)}
      </p>
      {idle ? (
        <p className="px-3 py-1 text-xs text-faint">{filtered ? 'No matching tasks' : 'No tasks'}</p>
      ) : (
        <div className="min-h-0 flex-1 space-y-1.5 overflow-y-auto px-1.5 pb-1.5">
          {items.map((item) => (
            <div key={item.task.id} data-board-task={item.task.id}>
              <TaskCard item={item} selected={item.task.id === selectedId} />
            </div>
          ))}
          {hasMore && (
            <div className="px-1.5 pb-3 pt-1.5 text-center">
              {failed && (
                <p role="alert" className="mb-2 text-xs text-failure">
                  Could not load more tasks. Choose Show more to try again.
                </p>
              )}
              {/* aria-disabled, not disabled: a disabled button would lose the
                  focus while its tasks load. */}
              <Button
                variant="secondary"
                size="sm"
                className="w-full aria-disabled:opacity-50"
                aria-disabled={loading || !canPage}
                aria-label={loading ? `Loading… ${label}` : `Show more (${remaining} remaining), ${label}`}
                onFocus={() => {
                  buttonFocused.current = true
                }}
                onBlur={() => {
                  buttonFocused.current = false
                }}
                onClick={onShowMore}
              >
                {loading ? 'Loading…' : `Show more (${remaining} remaining)`}
              </Button>
            </div>
          )}
        </div>
      )}
    </section>
  )
}
