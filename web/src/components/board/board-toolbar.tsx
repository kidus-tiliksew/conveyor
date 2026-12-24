import { useSearch } from '@tanstack/react-router'
import type { ReactNode } from 'react'
import type { BoardSearch } from './board-search'
import { BoardViewSwitch } from './board-view-switch'

// The Board's second row, shared by Kanban and Graph
// (component-web-task-surfaces). Each view fills the left side with its own
// controls; the view switch closes the row at the same right edge in every
// view, so switching views never moves the switch. On a phone the switch stays
// beside the controls, which wrap on their own, so the canvas below keeps the
// height.
export function BoardToolbar({ children }: { children?: ReactNode }) {
  const search = useSearch({ strict: false }) as BoardSearch
  const view = search.view === 'map' ? 'map' : 'kanban'
  return (
    <div
      data-testid="board-toolbar"
      className="flex min-h-13 shrink-0 flex-wrap items-center gap-x-3 gap-y-2 border-b border-border px-4 py-2 text-xs text-muted max-md:flex-nowrap max-md:items-start lg:px-6"
    >
      <div className="flex min-w-0 flex-[1_1_auto] flex-wrap items-center gap-2 max-md:flex-1">{children}</div>
      <div className="ml-auto flex shrink-0 items-center gap-3">
        <BoardViewSwitch view={view} />
      </div>
    </div>
  )
}
