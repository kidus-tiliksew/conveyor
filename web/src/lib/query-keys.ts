// Cache keys shared across components (component-web-dashboard). Every key
// carries the workspace, so a read or invalidation can never address another
// workspace's entry.

/**
 * The one task-detail key: `useTaskDetail` reads it, and every mutation that
 * refreshes task detail invalidates it with the workspace captured when the
 * mutation started (component-web-task-surfaces).
 */
export function taskDetailQueryKey(workspace: string, taskId: string) {
  return ['task', workspace, taskId] as const
}

/** Every read of how a task's pull request changes approved checks. */
export function kitChangesQueryKey(workspace: string, taskId: string) {
  return ['verification-kit-changes', workspace, taskId] as const
}

export function taskFindingsQueryKey(workspace: string, taskId: string) {
  return ['task-findings', workspace, taskId] as const
}

/**
 * The one task-history page key (component-web-task-surfaces, History pages).
 * The empty cursor is the newest page. The task stream, dependency polling, and
 * mutations never invalidate this family.
 */
export function taskHistoryQueryKey(workspace: string, taskId: string, selection: string, cursor: string) {
  return ['task-history', workspace, taskId, selection, cursor] as const
}

/**
 * The workspace's decision list, the one read behind the Decisions surface,
 * each decision page, and the System Design attention surface's proposed
 * decisions (component-web-decision-surfaces). With a task ID it names the
 * list of that task's decisions alone. That key starts with the workspace
 * key, so refreshing or invalidating the workspace key reaches it too.
 */
export function decisionsQueryKey(workspace: string): readonly ['decisions', string]
export function decisionsQueryKey(
  workspace: string,
  originTaskId: string,
): readonly ['decisions', string, 'origin-task', string]
export function decisionsQueryKey(workspace: string, originTaskId?: string) {
  return originTaskId === undefined
    ? (['decisions', workspace] as const)
    : (['decisions', workspace, 'origin-task', originTaskId] as const)
}

/**
 * The workspace's decision citations from `GET /v1/decision-citations`, the
 * one read behind every citing-document count and list
 * (component-web-decision-surfaces).
 */
export function decisionCitationsQueryKey(workspace: string) {
  return ['decision-citations', workspace] as const
}

/**
 * Every crate read starts `['crates', workspace]`, so one prefix refreshes
 * the list, each crate, its insight view, and its activity (component-crates
 * invariant 18).
 */
export function cratesQueryKey(workspace: string, state: 'open' | 'closed' | 'all') {
  return ['crates', workspace, 'list', state] as const
}

export function crateQueryKey(workspace: string, crateId: string) {
  return ['crates', workspace, 'detail', crateId] as const
}

export function crateInsightQueryKey(workspace: string, crateId: string) {
  return ['crates', workspace, 'insight', crateId] as const
}

export function crateBriefingQueryKey(workspace: string, crateId: string) {
  return ['crates', workspace, 'briefing', crateId] as const
}

export function crateActivityQueryKey(workspace: string, crateId: string) {
  return ['crates', workspace, 'activity', crateId] as const
}

/**
 * Uncrated tasks on the Crates Independent view (req-crates AC-9.2). The key
 * sits under the crates prefix so a workspace change on the Crates routes and
 * every crate mutation refresh it with the crate lists.
 */
export function independentTasksQueryKey(workspace: string) {
  return ['crates', workspace, 'independent'] as const
}

/**
 * Placeholder data that never crosses workspaces. A query keeps its previous
 * result on screen only when the previous query's key names the same
 * workspace, so after a switch it shows its first-load state instead of the
 * previous workspace's data (component-web-dashboard, Shell and workspace
 * scoping). Each call returns a new function, so TanStack never reuses a
 * memoized placeholder from another workspace.
 */
export function sameWorkspacePlaceholder(workspace: string) {
  return <T>(previous: T | undefined, previousQuery?: { queryKey: readonly unknown[] }) =>
    previousQuery?.queryKey[1] === workspace ? previous : undefined
}

/**
 * The context a task-detail mutation records in `onMutate`: the workspace the
 * operator acted in. Its `onSuccess` refreshes that workspace's detail even when
 * the selection changed while the request was in flight.
 */
export interface MutationWorkspace {
  workspace: string
}

/**
 * Every environment read starts `['environments', workspace]`, so one prefix
 * refreshes the active list, the archived list, and the suggestions of that
 * workspace only (component-environments).
 */
export function environmentsQueryKey(workspace: string, archived: boolean) {
  return ['environments', workspace, archived ? 'archived' : 'active'] as const
}

export function environmentSuggestionsQueryKey(workspace: string) {
  return ['environments', workspace, 'suggestions'] as const
}

/** Every page of the pending environment proposals of a workspace. */
export function environmentProposalsQueryKey(workspace: string) {
  return ['environments', workspace, 'proposals'] as const
}

/**
 * A task's preview links and live status from the task read. It is apart from
 * the task detail key, so the task stream and its invalidations never read it
 * (component-production-feedback invariant 19). The key names whether the task
 * is merged, so a merge on an open page reads the live status that only a
 * merged task has.
 */
export function taskLiveStatusQueryKey(workspace: string, taskId: string, merged: boolean) {
  return ['task-live-status', workspace, taskId, merged ? 'merged' : 'open'] as const
}

/** Every decision mode read of a workspace, because a parent's change reaches its crates and tasks. */
export function decisionModesQueryKey(workspace: string) {
  return ['decision-mode', workspace] as const
}

export function decisionModeQueryKey(workspace: string, level: 'workspace' | 'crate' | 'task', id: string) {
  return [...decisionModesQueryKey(workspace), level, id] as const
}

/** One preview of a requirement edit. The key names both texts that it compares. */
export function requirementImpactQueryKey(
  workspace: string,
  requirementId: string,
  confirmed: number,
  candidate: number | 'draft',
) {
  return ['requirement-impact', workspace, requirementId, confirmed, candidate] as const
}

/** One page of the saved interviews. A draft itself is never cached, because every save must name its revision. */
export function interviewListQueryKey(workspace: string, offset: number) {
  return ['interviews', workspace, 'list', offset] as const
}
