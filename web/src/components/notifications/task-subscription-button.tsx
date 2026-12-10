import { type QueryClient, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Bell } from 'lucide-react'
import { useId } from 'react'
import {
  fetchTaskSubscription,
  setTaskSubscription,
  type TaskSubscription,
  type TaskSubscriptionState,
  taskSubscriptionQueryKey,
} from '../../lib/notifications'
import { cn } from '../../lib/utils'
import { Button } from '../ui/button'

type SubscriptionKey = ReturnType<typeof taskSubscriptionQueryKey>

// A read is stale when a write on the same key was in flight when it started,
// or a write started while it ran: the server may have answered with the state
// from before the write. Writes are found by their mutation key, which is the
// read's query key, so the fence is per workspace and task.
function writeOverlaps(queryClient: QueryClient, key: SubscriptionKey, readStartedAt: number) {
  return queryClient
    .getMutationCache()
    .findAll({ mutationKey: key, exact: true })
    .some((write) => write.state.status === 'pending' || write.state.submittedAt >= readStartedAt)
}

/**
 * The caller's own subscription on one task, read and set through the task
 * subscription API (req-operator-notifications AC-4.3, AC-5.1;
 * component-operator-notifications, Public surfaces). Any member who can view
 * the task sees it: it reads no gate capability, no outbound mail setting, and
 * no preference set. The parent keys it by workspace and task, so a new task
 * starts with no local error and no write in progress.
 *
 * The label shows only a state the server confirmed. A write never flips it
 * early, a read that overlaps a write keeps the confirmed view, and a write
 * updates only the key it started on.
 */
export function TaskSubscriptionButton({ workspace, taskId }: { workspace: string; taskId: string }) {
  const queryClient = useQueryClient()
  const queryKey = taskSubscriptionQueryKey(workspace, taskId)
  const descriptionId = useId()

  const query = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      const startedAt = Date.now()
      const stale = writeOverlaps(queryClient, queryKey, startedAt)
      const view = await fetchTaskSubscription(workspace, taskId, signal)
      const cached = queryClient.getQueryData<TaskSubscription>(queryKey)
      if (cached && (stale || writeOverlaps(queryClient, queryKey, startedAt))) return cached
      return view
    },
    enabled: taskId !== '',
  })

  const write = useMutation({
    mutationKey: queryKey,
    mutationFn: (target: TaskSubscriptionState) => setTaskSubscription(workspace, taskId, target),
    // A read in flight answers for the state before the write: stop it so it
    // cannot replace the written view.
    onMutate: () => queryClient.cancelQueries({ queryKey, exact: true }),
    onSuccess: (view) => queryClient.setQueryData(queryKey, view),
    // A failed write may or may not have reached the server. A fresh read
    // settles which state holds. The write is never sent again by itself.
    onError: () => queryClient.invalidateQueries({ queryKey, exact: true }),
  })

  // Busy states show as a disabled control with aria-busy and no animation,
  // so a sheet that waits for its animations to end is not held open.
  const view = query.data
  if (!view) {
    if (query.isError && query.fetchStatus !== 'fetching') {
      return (
        <div className="flex items-center gap-1.5" data-task-subscription="unavailable">
          <span role="alert" className="text-xs text-failure">
            Subscription unavailable
            <span className="sr-only"> {query.error.message}</span>
          </span>
          <Button type="button" variant="outline" size="sm" onClick={() => void query.refetch()}>
            Try again
          </Button>
        </div>
      )
    }
    return (
      <div className="flex items-center" data-task-subscription="loading">
        <Button type="button" variant="outline" size="sm" disabled aria-busy="true">
          <Bell aria-hidden="true" />
          Read subscription…
        </Button>
      </div>
    )
  }

  const busy = write.isPending
  const target: TaskSubscriptionState = view.subscribed ? 'unsubscribed' : 'subscribed'
  return (
    <div
      className="flex flex-wrap items-center gap-x-1.5 gap-y-1"
      data-task-subscription={view.subscribed ? 'subscribed' : 'unsubscribed'}
    >
      <Button
        type="button"
        variant={view.subscribed ? 'secondary' : 'outline'}
        size="sm"
        aria-pressed={view.subscribed}
        aria-busy={busy || undefined}
        aria-describedby={view.subscribed ? descriptionId : undefined}
        disabled={busy}
        onClick={() => write.mutate(target)}
      >
        <Bell className={cn(view.subscribed && 'fill-current')} aria-hidden="true" />
        {view.subscribed ? 'Subscribed' : 'Subscribe'}
      </Button>
      {view.subscribed && (
        <span id={descriptionId} className="sr-only">
          Unsubscribe from this task
        </span>
      )}
      {write.isError && !busy && (
        <span role="alert" className="text-xs text-failure">
          {write.error.message}
        </span>
      )}
    </div>
  )
}
