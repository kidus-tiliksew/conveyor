import type { QueryClient } from '@tanstack/react-query'

/**
 * Reads again what a change of an environment can alter: the settings of the
 * workspace, and the preview links that tasks, crates, and verification entries
 * show.
 */
export function refreshEnvironmentReads(queryClient: QueryClient, workspace: string) {
  void queryClient.invalidateQueries({ queryKey: ['environments', workspace] })
  void queryClient.invalidateQueries({ queryKey: ['task-live-status', workspace] })
  void queryClient.invalidateQueries({ queryKey: ['verification-summary', workspace] })
  void queryClient.invalidateQueries({ queryKey: ['crates', workspace] })
}
