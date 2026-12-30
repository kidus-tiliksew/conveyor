import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { useState } from 'react'
import { fetchInterviews } from '../../../lib/api'
import { interviewListQueryKey } from '../../../lib/query-keys'
import { useWorkspaceSelection } from '../../app-shell'
import { Button } from '../../ui/button'
import { Dialog } from '../../ui/dialog'
import { ErrorState } from '../../ui/error-state'
import { Skeleton } from '../../ui/skeleton'

const pageSize = 10

/** Opens the saved interviews of the workspace. Nothing is read before a person asks for the list. */
export function ResumeInterviews({ label = 'Resume interview' }: { label?: string }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <Button size="sm" variant="secondary" onClick={() => setOpen(true)}>
        {label}
      </Button>
      {open && <ResumeDialog onClose={() => setOpen(false)} />}
    </>
  )
}

function ResumeDialog({ onClose }: { onClose: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const [offset, setOffset] = useState(0)
  const page = useQuery({
    queryKey: interviewListQueryKey(workspace, offset),
    queryFn: ({ signal }) => fetchInterviews(workspace, pageSize, offset, signal),
    enabled: Boolean(workspace),
    staleTime: 0,
  })
  const items = page.data?.items ?? []
  const total = page.data?.total ?? 0
  return (
    <Dialog onClose={onClose} label="Saved interviews">
      <div className="border-b border-border px-5 py-4">
        <h2 className="text-base font-semibold tracking-tight">Saved interviews</h2>
        <p className="mt-0.5 text-sm text-muted">Continue where you or your agent stopped.</p>
      </div>
      <div className="px-5 py-4">
        {page.isPending && <Skeleton className="h-24" />}
        {page.isError && (
          <ErrorState
            title="The saved interviews did not load"
            error={page.error}
            fallback="Try again."
            onRetry={() => void page.refetch()}
            retrying={page.isFetching}
          />
        )}
        {page.data && items.length === 0 && <p className="text-sm text-muted">There is no saved interview here.</p>}
        {items.length > 0 && (
          <ul className="divide-y divide-border">
            {items.map((item) => (
              <li key={item.id}>
                <Link
                  to="/w/$workspaceId/start"
                  params={{ workspaceId: workspace }}
                  search={{ interview: item.id }}
                  onClick={onClose}
                  className="-mx-2 block rounded-md px-2 py-3 hover:bg-raised/60"
                >
                  <span className="block text-sm font-medium wrap-anywhere">
                    {item.project_kind === 'new' ? 'New project' : 'New area'}
                    {item.repository && ` in ${item.repository}`}
                  </span>
                  <span className="block text-xs text-muted">
                    Saved <time dateTime={item.updated_at}>{new Date(item.updated_at).toLocaleString()}</time>
                    {' · '}
                    <span className="font-mono wrap-anywhere">{item.id}</span>
                  </span>
                </Link>
              </li>
            ))}
          </ul>
        )}
        <div className="mt-4 flex items-center justify-between gap-2 border-t border-border pt-4">
          <p className="text-xs text-muted" aria-live="polite">
            {total > 0 && items.length > 0 && `${offset + 1} to ${offset + items.length} of ${total}`}
          </p>
          <div className="flex gap-2">
            {(offset > 0 || total > pageSize) && (
              <>
                <Button
                  variant="secondary"
                  disabled={offset === 0 || page.isFetching}
                  onClick={() => setOffset(Math.max(0, offset - pageSize))}
                >
                  Newer
                </Button>
                <Button
                  variant="secondary"
                  disabled={offset + items.length >= total || page.isFetching}
                  onClick={() => setOffset(offset + pageSize)}
                >
                  Older
                </Button>
              </>
            )}
            <Button variant="ghost" onClick={onClose}>
              Close
            </Button>
          </div>
        </div>
      </div>
    </Dialog>
  )
}
