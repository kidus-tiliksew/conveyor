import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useMemo } from 'react'
import {
  fetchTaskActivity,
  fetchTaskAudit,
  fetchVerificationPage,
  fetchVerificationSummary,
  JSONReadError,
} from '../../lib/api'
import { stageGroups } from '../../lib/contracts'
import { taskDetailQueryKey } from '../../lib/query-keys'
import type { ActivityItem, TaskAuditKind, VerificationCollection } from '../../lib/types'
import { useTaskStream } from '../../lib/use-task-stream'
import { useBoardLanesSnapshot, useWorkspaceSelection } from '../app-shell'

// Reads a query's abort signal one microtask after the query function starts.
// React StrictMode mounts, unmounts, and remounts every effect once in
// development, and TanStack Query cancels an in-flight read whose signal was
// already read when its last observer leaves, so a synchronous read would
// abort and repeat every first read. Deferring it lets the rehearsal pass;
// a real unmount, task change, or workspace change still aborts the read.
export async function withQuerySignal<T>(
  context: { signal: AbortSignal },
  read: (signal: AbortSignal) => Promise<T>,
): Promise<T> {
  await Promise.resolve()
  return read(context.signal)
}

// A task activity 404 means missing unless the code names a hidden workspace.
export function isTaskNotFound(error: unknown) {
  return error instanceof JSONReadError && error.status === 404 && error.code !== 'workspace_not_found'
}

// Shared by the sheet and the full page: the task-detail query plus the SSE
// stream that keeps it (and the board) fresh.
export function useTaskDetail(taskId: string) {
  const { workspace } = useWorkspaceSelection()
  const query = useQuery({
    queryKey: taskDetailQueryKey(workspace, taskId),
    queryFn: (context) => withQuerySignal(context, (signal) => fetchTaskActivity(workspace, taskId, signal)),
    retry: (failures, error) => !isTaskNotFound(error) && failures < 1,
    // No interval. A dependency can merge without emitting an event on this
    // task, so the workspace change stream also refreshes this entry when a
    // frame names one of its blocking tasks (component-web-dashboard,
    // Workspace change stream).
    // A bounded view can weigh more than a megabyte, and the task stream keeps
    // it current, so returning to the tab sends no detail read.
    refetchOnWindowFocus: false,
  })
  useTaskStream(taskId, workspace)
  return query
}

const verificationQueryOptions = {
  retry: false,
  staleTime: Infinity,
  gcTime: 0,
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  refetchInterval: false,
} as const

// Whether the task reads verification at all: the predicate
// VerificationVerdictLine applies before it queries the summary.
export function taskHasVerifyStage(item: ActivityItem) {
  return Boolean(
    item.task.policy_contract?.verify_stage ||
      (item.work_orders ?? []).some((order) => order.stage === 'verify') ||
      item.task.next_stage === 'verify',
  )
}

// These families are independent of task activity and SSE invalidation.
export function useTaskVerification(taskId: string, enabled = true) {
  const { workspace } = useWorkspaceSelection()
  return useInfiniteQuery({
    queryKey: ['verification-summary', workspace, taskId],
    queryFn: ({ pageParam, signal }) => fetchVerificationSummary(workspace, taskId, pageParam, signal),
    initialPageParam: '',
    // A body without contexts (an older or malformed answer) has no next page.
    getNextPageParam: (page) => page.contexts?.next_cursor || undefined,
    enabled: enabled && Boolean(workspace && taskId),
    ...verificationQueryOptions,
  })
}

export function useVerificationPages(
  taskId: string,
  contextId: string,
  collection: VerificationCollection,
  limit?: number,
) {
  const { workspace } = useWorkspaceSelection()
  return useInfiniteQuery({
    queryKey: ['verification-page', workspace, taskId, contextId, collection, limit ?? 0],
    queryFn: ({ pageParam, signal }) =>
      fetchVerificationPage(workspace, taskId, contextId, collection, pageParam, signal, limit),
    initialPageParam: '',
    getNextPageParam: (page) => page.next_cursor || undefined,
    enabled: Boolean(workspace && taskId && contextId),
    ...verificationQueryOptions,
  })
}

// Enabled only by an open individual disclosure (component-web-dashboard).
// The separate family is never invalidated by task SSE or dependency polling.
export function useTaskAudit(taskId: string, kind: TaskAuditKind, recordId: string, open: boolean) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  useEffect(() => {
    if (!open) return
    return () => {
      void queryClient.cancelQueries({ queryKey: ['task-audit', workspace, taskId, kind, recordId], exact: true })
    }
  }, [queryClient, workspace, taskId, kind, recordId, open])
  return useQuery({
    queryKey: ['task-audit', workspace, taskId, kind, recordId],
    queryFn: ({ signal }) => fetchTaskAudit(workspace, taskId, kind, recordId, signal),
    enabled: Boolean(open && workspace && taskId && recordId),
    retry: false,
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    refetchInterval: false,
  })
}

// Previous and Next follow the cards that the Kanban view has loaded: columns
// left to right, and each column in the order the server sent. The columns come
// from the cache, so navigation sends no board request. Without an active
// Kanban view (the full route, the Board map, a pending read) there are no
// neighbours and no note.
export function useTaskOrder(taskId: string) {
  const board = useBoardLanesSnapshot()
  return useMemo(() => {
    if (!board) return { previousId: undefined, nextId: undefined, windowEdge: '' }
    const order = stageGroups.flatMap(({ key }) => board.lanes[key].items.map((item) => item.task.id))
    const index = order.indexOf(taskId)
    if (index < 0) {
      return { previousId: undefined, nextId: undefined, windowEdge: 'This task is not on the loaded board.' }
    }
    const notes: string[] = []
    const lane = stageGroups.find(({ key }) => board.lanes[key].items.at(-1)?.task.id === taskId)
    if (lane && board.lanes[lane.key].items.length < board.lanes[lane.key].total) {
      notes.push(`Choose Show more in ${lane.label} to see more tasks there.`)
    }
    if (index === order.length - 1) notes.push('This is the last task on the loaded board.')
    return { previousId: order[index - 1], nextId: order[index + 1], windowEdge: notes.join(' ') }
  }, [board, taskId])
}
