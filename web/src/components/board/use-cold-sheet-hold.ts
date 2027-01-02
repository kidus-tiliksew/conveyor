import { useQueryClient } from '@tanstack/react-query'
import { useParams } from '@tanstack/react-router'
import { useCallback, useEffect, useState, useSyncExternalStore } from 'react'
import { taskDetailQueryKey } from '../../lib/query-keys'
import { useWorkspaceSelection } from '../app-shell'

// A link to a task opens its sheet over a Board that has loaded nothing yet.
// The Board's own read of every column is slow, and when it starts with the
// sheet's detail read it slows the detail that the person came for. So while
// the open sheet's detail has not answered, the Board holds back each read
// that has nothing cached. A read with cached columns never waits.
//
// The hold ends for good on this Board once the detail answers or fails, or
// once the sheet closes. A Board that showed its columns first never holds,
// so opening a sheet from a loaded Board changes nothing behind it.
//
// Only the Board reads this hold: the reads it delays are the Board's, and the
// detail it waits for is the one query every task sheet starts.
export function useColdSheetHold(): boolean {
  const { workspace } = useWorkspaceSelection()
  const { taskId } = useParams({ strict: false }) as { taskId?: string }
  const queryClient = useQueryClient()
  const subscribe = useCallback(
    (onChange: () => void) => {
      let active = true
      // Cache events can fire while another component renders; read after it.
      const unsubscribe = queryClient.getQueryCache().subscribe(() => queueMicrotask(() => active && onChange()))
      return () => {
        active = false
        unsubscribe()
      }
    },
    [queryClient],
  )
  const detailSettled = useSyncExternalStore(subscribe, () => {
    if (!taskId) return true
    // Without a workspace nothing reads yet, so there is nothing to release.
    if (!workspace) return false
    const status = queryClient.getQueryState(taskDetailQueryKey(workspace, taskId))?.status
    return status === 'success' || status === 'error'
  })
  const [released, setReleased] = useState(false)
  const holding = !released && !detailSettled
  useEffect(() => {
    if (!holding) setReleased(true)
  }, [holding])
  return holding
}
