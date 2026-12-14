import { useQuery } from '@tanstack/react-query'
import { fetchAssignableCompanions } from '../../lib/api'
import type { AssignableCompanion } from '../../lib/types'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'

export function assignableCompanionsQueryKey(workspace: string) {
  return ['assignable-companions', workspace] as const
}

export interface AssignableCompanions {
  // The caller holds set_assignee in a known workspace, so the read is allowed.
  allowed: boolean
  // The connections of the latest successful read, or none. A caller without
  // set_assignee, a pending first read, and a failed read or refetch all get
  // none, so a cached list never outlives the permission or a failure.
  companions: AssignableCompanion[]
  status: 'idle' | 'pending' | 'success' | 'error'
  // Starts a fresh read for a caller with set_assignee, joining one that is
  // already running. It does nothing for any other caller.
  refresh: () => void
}

// The assignable Companion connections that the assignee control and the
// assignee filter offer. The read needs set_assignee
// (component-companions, Public surfaces), so a caller without it makes no
// read at all: a refused read is not the guard. The member roster is a
// separate read, so a failure here leaves the members usable. The read has no
// retry and no interval. A new mount reads again, so each open of the control
// starts a fresh read. The read runs only while `active` is true.
export function useAssignableCompanions(active = true): AssignableCompanions {
  const { workspace } = useWorkspaceSelection()
  const canAssign = useWorkspaceCapability('set_assignee')
  const allowed = Boolean(workspace) && canAssign
  const query = useQuery({
    queryKey: assignableCompanionsQueryKey(workspace),
    queryFn: ({ signal }) => fetchAssignableCompanions(workspace, signal),
    enabled: allowed && active,
    staleTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
  })
  const refresh = () => {
    if (allowed) void query.refetch({ cancelRefetch: false })
  }
  if (!allowed) return { allowed, companions: [], status: 'idle', refresh }
  // A list read before this mount is not shown while the fresh read runs or
  // waits for the network, so a refused, failed, or paused fresh read never
  // leaves an earlier list on screen.
  if (query.fetchStatus !== 'idle') return { allowed, companions: [], status: 'pending', refresh }
  if (query.status === 'error') return { allowed, companions: [], status: 'error', refresh }
  if (query.status === 'success') return { allowed, companions: query.data, status: 'success', refresh }
  return { allowed, companions: [], status: active ? 'pending' : 'idle', refresh }
}
