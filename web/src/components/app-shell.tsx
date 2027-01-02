import { type QueryClient, queryOptions, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, Outlet, useNavigate, useRouter, useRouterState } from '@tanstack/react-router'
import {
  Activity,
  FileCode2,
  FolderGit2,
  Inbox,
  Kanban,
  LogOut,
  type LucideIcon,
  Menu,
  MessagesSquare,
  Package,
  Plus,
  Scale,
  Settings,
  SunMoon,
  Workflow,
} from 'lucide-react'
import {
  createContext,
  type ReactNode,
  type RefObject,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
} from 'react'
import {
  archiveWorkspace,
  fetchBlueprints,
  fetchCallerIdentity,
  fetchPendingProposals,
  fetchWorkspace,
  fetchWorkspaceMembers,
  fetchWorkspaces,
  isWorkspaceNotFound,
  onWorkspaceRead,
  signOutDashboardSession,
  type WorkspaceArchiveResult,
  WorkspacesError,
} from '../lib/api'
import { CompanionRequestError } from '../lib/companions'
import type { GroupKey } from '../lib/contracts'
import { sameWorkspacePlaceholder } from '../lib/query-keys'
import type { CallerIdentity, WorkspaceCapability, WorkspaceRecord, WorkspaceRole } from '../lib/types'
import { useMediaQuery, wideLayoutQuery } from '../lib/use-media-query'
import { cn } from '../lib/utils'
import { startWorkspaceChangeRefresh } from '../lib/workspace-changes'
import {
  appendBoardLane,
  type BoardLanesSnapshot,
  boardLaneReadRunning,
  boardLanesExpanded,
  boardLanesQueryKey,
  boardLanesWithoutTag,
  refreshBoardLanes,
} from './board/board-lanes'
import { ThemeProvider, useTheme } from './theme-provider'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Sheet } from './ui/sheet'

// The page's workspace is the one its address names (req-workspace-addresses
// REQ-1): `/w/<id>/…` when `<id>` is one of the caller's memberships, and ''
// otherwise. `switchWorkspace` opens the chosen workspace's Board as an
// ordinary history entry (AC-1.5).
// `archiveWorkspace` sends one archive and, on success, leaves the workspace.
// The shell owns it, because the page that asked can be gone when the answer
// arrives. `mayArchive` answers from the caches and the address of the moment,
// which can be newer than what the page shows. `mainRef` is the region that
// takes the focus after that move.
const WorkspaceContext = createContext<{
  workspace: string
  switchWorkspace: (id: string) => void
  archiveWorkspace: (id: string, name: string) => Promise<WorkspaceArchiveResult>
  mayArchive: (id: string, name: string) => boolean
  mainRef?: RefObject<HTMLElement | null>
}>({
  workspace: '',
  switchWorkspace: () => {},
  archiveWorkspace: async () => ({ kind: 'unconfirmed' }),
  mayArchive: () => false,
})

export function useWorkspaceSelection() {
  return useContext(WorkspaceContext)
}

const storedWorkspaceKey = 'conveyor-workspace'

// The browser's remembered workspace: written when a member opens a scoped
// address (AC-1.3) and read only to resolve an address that names no
// workspace (AC-1.8, AC-1.9). No request takes its workspace from here, so a
// tab never acts on the workspace another tab opened last (AC-1.7).
export function readStoredWorkspace() {
  try {
    return localStorage.getItem(storedWorkspaceKey) ?? ''
  } catch {
    return ''
  }
}

function writeStoredWorkspace(workspace: string) {
  try {
    localStorage.setItem(storedWorkspaceKey, workspace)
  } catch {
    // Storage is best effort; the address still names the workspace.
  }
}

// Another tab can have stored another choice since, and that one stays.
function forgetStoredWorkspace(workspace: string) {
  if (readStoredWorkspace() !== workspace) return
  try {
    localStorage.removeItem(storedWorkspaceKey)
  } catch {
    // Storage is best effort; a workspace outside the list is never opened.
  }
}

function workspaceListQuery(queryClient: QueryClient) {
  return queryClient.getQueryCache().find<WorkspaceRecord[]>({ queryKey: ['workspaces'], exact: true })
}

/**
 * Reads the workspace list again and returns the new list. A read that already
 * runs can predate the reason for this one, so this read replaces it. A failure
 * keeps the cached list and rejects.
 */
export async function rereadWorkspaces(queryClient: QueryClient): Promise<WorkspaceRecord[]> {
  const list = await workspaceListQuery(queryClient)?.fetch(undefined, { cancelRefetch: true })
  if (!list) throw new Error('The workspace list is not loaded.')
  return list
}

// Takes an archived workspace out of the cached list and returns the rest. An
// older read stops first, because its answer would bring the workspace back.
async function retireWorkspace(queryClient: QueryClient, workspace: string): Promise<WorkspaceRecord[]> {
  await queryClient.cancelQueries({ queryKey: ['workspaces'], exact: true })
  queryClient.setQueryData<WorkspaceRecord[]>(['workspaces'], (list) => list?.filter((item) => item.id !== workspace))
  return queryClient.getQueryData<WorkspaceRecord[]>(['workspaces']) ?? []
}

// The reads that do not go through the request functions of api.ts. Their
// failure keeps the server's code, so the cache tells when one is refused.
const companionReads: readonly unknown[] = ['companions', 'companion-agents']

// Every workspace page keeps the two reads that use this. Asking again about a
// workspace that is gone cannot succeed, so only another failure gets a retry.
function retryWorkspaceRead(failures: number, error: unknown) {
  return !isWorkspaceNotFound(error) && failures < 1
}

// The workspace segment of a `/w/<id>/…` pathname, or '' for an unscoped one.
export function addressWorkspace(pathname: string) {
  const match = /^\/w\/([^/]+)/.exec(pathname)
  if (!match) return ''
  try {
    return decodeURIComponent(match[1])
  } catch {
    return ''
  }
}

// The pathname below the workspace prefix: `/w/demo/inbox` reads `/inbox`, and
// the Board `/w/demo/` reads `/`.
export function workspacePagePath(pathname: string) {
  const match = /^\/w\/[^/]+(\/.*)?$/.exec(pathname)
  if (!match) return pathname
  return match[1] || '/'
}

// Slow-changing shared reads stay fresh for five minutes: identity, members,
// blueprints, and the task sheet's System Design collection. Their existing
// mutation invalidations still refresh them at once, and a workspace switch or
// sign-out still drops them (component-web-dashboard, Server-state discipline).
export const slowReadStaleTime = 5 * 60_000

// Registered in main.tsx as the family defaults of caller-identity,
// workspace-members, and blueprints, so a reader outside the shell that sets
// no stale time of its own shares the same freshness.
export const slowReadQueryDefaults = { staleTime: slowReadStaleTime }

// One option factory per slow read: the shell's hooks and the task sheet's
// mount-time prefetch build from these, so a prefetched entry and its later
// observer share one key, one request, and one stale time.
//
// The caller's identity in the workspace the key names; '' is the unscoped
// creation-right read. The workspace captured in the query key is the one the
// request names, so every entry holds exactly that workspace's projection.
export function callerIdentityQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: ['caller-identity', workspace],
    queryFn: () => fetchCallerIdentity(workspace),
    retry: false,
    staleTime: slowReadStaleTime,
  })
}

export function workspaceMembersQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: ['workspace-members', workspace],
    queryFn: () => fetchWorkspaceMembers(workspace),
    enabled: Boolean(workspace),
    staleTime: slowReadStaleTime,
    retry: false,
  })
}

// No interval here: only the Blueprints routes poll (useBlueprints).
export function blueprintsQueryOptions(workspace: string) {
  return queryOptions({
    queryKey: ['blueprints', workspace],
    queryFn: () => fetchBlueprints(workspace),
    enabled: Boolean(workspace),
    staleTime: slowReadStaleTime,
  })
}

function useCallerIdentity() {
  const { workspace } = useWorkspaceSelection()
  return useQuery({ ...callerIdentityQueryOptions(workspace), enabled: Boolean(workspace) })
}

// Dashboard affordances follow the capability list the server serves for the
// selected workspace; the browser holds no role-to-capability table
// (req-accounts-and-membership AC-5.1). This is presentation only: every
// request still crosses the server capability boundary, while a viewer never
// sees a control that can only be refused. No workspace, a pending or failed
// read, and a missing or empty list all deny, including a failed refetch over
// an earlier successful projection.
export function useWorkspaceCapability(capability: WorkspaceCapability) {
  const { workspace } = useWorkspaceSelection()
  const identity = useCallerIdentity()
  if (!workspace || identity.status !== 'success') return false
  return identity.data.capabilities?.includes(capability) ?? false
}

// The caller's own workspace-creation right. It is read unscoped:
// fetchCallerIdentity('') sends neither workspace_id nor X-Workspace-ID,
// whatever the stored selection, and the query runs with no selection and no
// memberships. Only a successful read whose can_create_workspaces is exactly
// true allows; pending, failed, missing, or malformed reads deny, including a
// failed refetch over an earlier successful read. The entry follows the
// shell's cache rules, so a workspace switch or sign-out drops it
// (component-web-dashboard). Presentation only: the server authorizes
// POST /v1/workspaces again.
export function useWorkspaceCreationStatus(): 'pending' | 'allowed' | 'denied' {
  const identity = useQuery(callerIdentityQueryOptions(''))
  if (identity.status === 'pending') return 'pending'
  if (identity.status === 'success' && identity.data.can_create_workspaces === true) return 'allowed'
  return 'denied'
}

export function useCanCreateWorkspaces() {
  return useWorkspaceCreationStatus() === 'allowed'
}

// The server's ascending role chain for the selected workspace, used for the
// membership picker's options and highest-role emphasis. Empty until a
// successful read serves it.
export function useWorkspaceRoles(): WorkspaceRole[] {
  const { workspace } = useWorkspaceSelection()
  const identity = useCallerIdentity()
  if (!workspace || identity.status !== 'success') return []
  return identity.data.roles ?? []
}

type ActivityFilter = Record<string, string | string[] | undefined>

// One queue for each client keeps the Board's reads apart: a refresh and a Show
// more never run at the same time. WorkspaceProvider owns the only refresh clock
// below. A cancelled read, such as one that a workspace switch cancels, leaves
// the queue at once, so the next workspace never waits for its reply.
const activityRequestTails = new WeakMap<QueryClient, Promise<void>>()

function enqueueActivityRequest<T>(
  queryClient: QueryClient,
  signal: AbortSignal,
  request: () => Promise<T>,
): Promise<T> {
  const previous = activityRequestTails.get(queryClient) ?? Promise.resolve()
  const current = previous.then(
    () =>
      new Promise<T>((resolve, reject) => {
        signal.throwIfAborted()
        signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        request().then(resolve, reject)
      }),
  )
  activityRequestTails.set(
    queryClient,
    current.then(
      () => undefined,
      () => undefined,
    ),
  )
  return current
}

// List-valued filter members are disjunctions, so their order has no semantic
// meaning. Canonicalizing them makes equivalent Board selections share one
// Query entry and one conditional-revalidation history.
function normalizeActivityFilter(filter?: ActivityFilter): Record<string, string[]> {
  return Object.fromEntries(
    Object.entries(filter ?? {})
      .sort(([left], [right]) => left.localeCompare(right))
      .flatMap(([key, value]) => {
        const values = (Array.isArray(value) ? value : value ? [value] : []).slice().sort()
        return values.length > 0 ? [[key, values] as const] : []
      }),
  )
}

// What the person did below the columns of one workspace and filter: the
// columns that load more, and the refresh count at which a column's last Show
// more failed.
interface BoardLaneMarks {
  selection: string
  loading: Partial<Record<GroupKey, true>>
  failed: Partial<Record<GroupKey, number>>
}

// The Board's columns, read as one cache entry. Every read of it goes through
// the workspace's request queue, so a refresh and a Show more never overlap.
// WorkspaceProvider refreshes the entry; nothing here runs on a timer.
// `holdUncached` holds back a read only while this selection has nothing
// cached, so columns already on screen keep refreshing as before.
export function useBoardLanes(filter?: ActivityFilter, enabled = true, holdUncached = false) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const lanesOf = { workspace, filter: normalizeActivityFilter(filter) }
  const queryKey = boardLanesQueryKey(lanesOf)
  const selection = JSON.stringify(queryKey)
  const held = holdUncached && queryClient.getQueryData(queryKey) === undefined
  const query = useQuery({
    queryKey,
    queryFn: ({ signal }) =>
      enqueueActivityRequest(queryClient, signal, () => refreshBoardLanes(queryClient, lanesOf, signal)),
    enabled: enabled && !held && !!workspace,
    // Only a Board with nothing to show tries again by itself. A failed refresh
    // keeps the columns and waits for the next change.
    retry: (failures) => failures < 1 && queryClient.getQueryData(queryKey) === undefined,
    // A filter change keeps the previous columns on screen; a workspace switch
    // shows the first-load state instead.
    placeholderData: sameWorkspacePlaceholder(workspace),
    refetchInterval: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  const { data } = query

  const [marks, setMarks] = useState<BoardLaneMarks>({ selection, loading: {}, failed: {} })
  const paging = useRef<{ controller: AbortController; loading: Set<GroupKey> }>(undefined)
  useEffect(() => {
    const scope = { controller: new AbortController(), loading: new Set<GroupKey>() }
    paging.current = scope
    setMarks({ selection, loading: {}, failed: {} })
    return () => {
      scope.controller.abort()
      // Each visit starts at the first page, so an opened entry is not kept.
      const key = JSON.parse(selection) as typeof queryKey
      if (boardLanesExpanded(queryClient.getQueryData(key))) queryClient.removeQueries({ queryKey: key, exact: true })
    }
  }, [queryClient, selection])

  const canPage = enabled && !held && data !== undefined && !query.isPlaceholderData
  const showMore = (lane: GroupKey) => {
    const scope = paging.current
    // The set is read and written in the same turn, so a second press cannot
    // pass before the first one renders.
    if (!canPage || !scope || scope.loading.has(lane)) return
    scope.loading.add(lane)
    const settle = (failedAt?: number) => {
      scope.loading.delete(lane)
      if (scope.controller.signal.aborted) return
      setMarks((current) => ({
        ...current,
        loading: { ...current.loading, [lane]: undefined },
        failed: { ...current.failed, [lane]: failedAt },
      }))
    }
    setMarks((current) => ({
      ...current,
      loading: { ...current.loading, [lane]: true },
      failed: { ...current.failed, [lane]: undefined },
    }))
    void appendBoardLane(queryClient, lanesOf, lane, scope.controller.signal, (request) =>
      enqueueActivityRequest(queryClient, scope.controller.signal, request),
    ).then(
      () => settle(),
      () => settle(queryClient.getQueryData<BoardLanesSnapshot>(queryKey)?.pass),
    )
  }
  const shown = marks.selection === selection ? marks : undefined
  return {
    data,
    isFetching: query.isFetching,
    error: query.error,
    refetch: query.refetch,
    canPage,
    showMore,
    laneLoading: (lane: GroupKey) => shown?.loading[lane] === true,
    laneFailed: (lane: GroupKey) => data !== undefined && shown?.failed[lane] === data.pass,
  }
}

export function useWorkspaceMembers() {
  const { workspace } = useWorkspaceSelection()
  return useQuery(workspaceMembersQueryOptions(workspace))
}

// Blueprint anchors left the activity feed, so this projection
// is the only place the dashboard can resolve one — the Blueprints surface,
// the anchor's own detail, and a child's parent reference all read it. It
// has no interval: the workspace change stream refreshes it only on the
// Blueprints routes, so a task sheet or full task route reading a parent's
// title keeps the five-minute slow read (component-web-dashboard, Workspace
// change stream).
export function useBlueprints() {
  const { workspace } = useWorkspaceSelection()
  return useQuery(blueprintsQueryOptions(workspace))
}

function isBlueprintsPath(pathname: string) {
  const path = workspacePagePath(pathname)
  return path === '/blueprints' || path.startsWith('/blueprints/')
}

function isCratesPath(pathname: string) {
  const path = workspacePagePath(pathname)
  return path === '/crates' || path.startsWith('/crates/')
}

// The two Forum routes, the only place Forum reads refresh from the stream.
// The Start interview shows one question at a time, so it takes the whole
// screen. Its own bar holds the way back.
function isStartPath(pathname: string) {
  return /^\/start\/?$/.test(workspacePagePath(pathname))
}

function isForumPath(pathname: string) {
  const path = workspacePagePath(pathname)
  return path === '/forum' || path.startsWith('/forum/')
}

// The Board's columns as they are on screen, read from the Query cache without
// mounting an observer or sending a request. The Kanban view is the only
// observer, so its entry is the one active Board entry of the workspace. No
// active entry, more than one, or one without data yields nothing: an inactive
// cached entry is never read, and nothing pages or fetches.
export function useBoardLanesSnapshot(): BoardLanesSnapshot | undefined {
  const { workspace } = useWorkspaceSelection()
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
  const snapshot = useCallback(() => {
    if (!workspace) return undefined
    const boards = queryClient
      .getQueryCache()
      .findAll({ queryKey: ['activity', workspace, 'board-lanes'], type: 'active' })
    return boards.length === 1 ? (boards[0].state.data as BoardLanesSnapshot | undefined) : undefined
  }, [queryClient, workspace])
  return useSyncExternalStore(subscribe, snapshot)
}

export function useWorkspace() {
  const { workspace } = useWorkspaceSelection()
  return useQuery({
    queryKey: ['workspace', workspace],
    queryFn: () => fetchWorkspace(workspace),
    enabled: !!workspace,
    staleTime: 60_000,
    retry: retryWorkspaceRead,
  })
}

export function usePendingProposals() {
  const { workspace } = useWorkspaceSelection()
  return useQuery({
    queryKey: ['pending-proposals', workspace],
    queryFn: () => fetchPendingProposals(workspace),
    enabled: Boolean(workspace),
    staleTime: 15_000,
    retry: retryWorkspaceRead,
    // No interval: the workspace change stream refreshes it
    // (component-web-dashboard, Workspace change stream).
    refetchOnWindowFocus: true,
    refetchOnReconnect: 'always',
  })
}

// Only a 401 means the dashboard session is gone (req-invitations-and-sign-in
// AC-4.3). A network rejection, a 5xx, or another 4xx is a failed read of a
// session that may still be valid.
function isSignedOut(error: unknown) {
  return error instanceof WorkspacesError && error.status === 401
}

const workspacesRetryDelaysMs = [1_000, 2_000] as const

// The retry policy of the workspace list, registered as the `['workspaces']`
// query defaults so every reader of the list fetches with it, whichever one
// triggers a focus or reconnect refetch (component-web-dashboard). A non-401
// failure is retried twice, after 1 s and then 2 s; a 401 is never retried.
// A reader that mounts does not refetch: the shell's own reader stays mounted
// for the session, and a page the router renders briefly while leaving for
// `/sign-in` must send no read after a 401. A failed read is not repeated on
// mount either. Focus, reconnect, and Retry still refetch.
export const workspacesQueryDefaults = {
  refetchOnMount: false,
  retryOnMount: false,
  retry: (failureCount: number, error: unknown) => !isSignedOut(error) && failureCount < workspacesRetryDelaysMs.length,
  retryDelay: (failureCount: number) =>
    workspacesRetryDelaysMs[Math.min(failureCount, workspacesRetryDelaysMs.length - 1)],
}

// Pages that render outside the workspace shell: they read no workspace list,
// open no stream, and redirect to no workspace (component-web-dashboard
// invariant 1; req-mcp-oauth REQ-3). The reply page is for people with no
// account (component-reply-links invariant 14; req-workspace-addresses
// AC-1.1).
// The router keeps a trailing slash and matches `/reply/` to the reply page,
// so that address is unscoped too. The other unscoped paths keep their exact
// addresses.
const unscopedPaths = new Set(['/sign-in', '/onboarding', '/oauth/authorize', '/reply', '/reply/'])

export function AppShell() {
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  if (unscopedPaths.has(pathname)) {
    return (
      <ThemeProvider>
        <Outlet />
      </ThemeProvider>
    )
  }
  return <AuthenticatedAppShell />
}

function AuthenticatedAppShell() {
  const navigate = useNavigate()
  const wide = useMediaQuery(wideLayoutQuery)
  const workspaces = useQuery({
    queryKey: ['workspaces'],
    queryFn: fetchWorkspaces,
  })
  // A 401 leaves for sign-in even over a cached list. Any other failure keeps
  // the cached list mounted, or offers Retry when no list has arrived yet.
  const signedOut = isSignedOut(workspaces.error)
  useEffect(() => {
    if (signedOut) void navigate({ to: '/sign-in', replace: true })
  }, [navigate, signedOut])

  return (
    <ThemeProvider>
      {signedOut || (workspaces.data === undefined && !workspaces.isError) ? (
        <div className="grid h-dvh place-items-center bg-background text-sm text-muted">Opening Conveyor…</div>
      ) : workspaces.data === undefined ? (
        <div className="grid h-dvh place-items-center bg-background px-6">
          <div role="alert" className="max-w-sm text-center">
            <h1 className="text-base font-semibold">Could not reach Conveyor</h1>
            <p className="mt-2 text-sm text-muted">Your session is still signed in. Check your connection and retry.</p>
            {/* A refetch without a cached list returns the shell to "Opening
                Conveyor…" until it settles, so one click starts one read. */}
            <Button className="mt-4" disabled={workspaces.isFetching} onClick={() => void workspaces.refetch()}>
              Retry
            </Button>
          </div>
        </div>
      ) : (
        <WorkspaceProvider workspaces={workspaces.data}>
          <ShellFrame wide={wide} />
        </WorkspaceProvider>
      )}
    </ThemeProvider>
  )
}

// Desktop keeps the two fixed navigation columns beside the content. Below
// the lg breakpoint they would leave a phone with no room to read, so the same
// rail and sidebar move into a drawer behind a top bar
// (component-web-dashboard). The dynamic viewport unit keeps the shell inside
// the visible area while a mobile browser shows or hides its own chrome. An
// address without a member workspace (the chooser, a redirect, a not-found
// page, workspace creation) shows the rail without the workspace sidebar.
function ShellFrame({ wide }: { wide: boolean }) {
  const { workspace, mainRef } = useWorkspaceSelection()
  const signOutRequest = useSignOutRequest()
  // An address outside the memberships keeps the rail, which offers the way out.
  const onStart = useRouterState({ select: (state) => isStartPath(state.location.pathname) })
  if (onStart && workspace) {
    return (
      <main ref={mainRef} className="h-dvh overflow-hidden bg-background outline-none">
        <Outlet />
      </main>
    )
  }
  return (
    <div className="flex h-dvh flex-col overflow-hidden bg-background lg:flex-row lg:bg-rail">
      {wide ? (
        <>
          <IconRail />
          {workspace && <NavSidebar signOutRequest={signOutRequest} />}
        </>
      ) : (
        <MobileNav signOutRequest={signOutRequest} />
      )}
      <main
        ref={mainRef}
        className="min-h-0 min-w-0 flex-1 overflow-hidden bg-background outline-none lg:my-2 lg:mr-2 lg:rounded-xl lg:border lg:border-border lg:shadow-sm"
      >
        <Outlet />
      </main>
    </div>
  )
}

type SignOutRequest = {
  status: 'idle' | 'pending' | 'failed'
  /** Takes the one place for a request. False means that a request already runs. */
  begin: () => boolean
  fail: () => void
  /** Whether a sidebar has shown the failure beside its button. */
  seen: boolean
  markSeen: () => void
}

// Fixed words, because the text of an answer can hold private details.
const signOutFailure = 'Could not sign out. Try again.'

// The sidebar goes away when the drawer closes or the window crosses the
// breakpoint. The frame keeps the state of the sign-out, so a new sidebar
// neither hides a failure nor sends a second request beside the first. The ref
// refuses a second click that arrives before React shows the disabled button.
// An accepted sign-out leaves the frame, so nothing resets it.
function useSignOutRequest(): SignOutRequest {
  const [status, setStatus] = useState<SignOutRequest['status']>('idle')
  const [seen, setSeen] = useState(false)
  const running = useRef(false)
  const begin = () => {
    if (running.current) return false
    running.current = true
    setStatus('pending')
    return true
  }
  const fail = () => {
    running.current = false
    setSeen(false)
    setStatus('failed')
  }
  const markSeen = useCallback(() => setSeen(true), [])
  return { status, begin, fail, seen, markSeen }
}

function WorkspaceProvider({ workspaces, children }: { workspaces: WorkspaceRecord[]; children: ReactNode }) {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const router = useRouter()
  // The address is the source of truth (req-workspace-addresses AC-1.3,
  // AC-1.7). An ID outside the memberships selects nothing, so no scoped read
  // names it and the remembered choice stays as it was (AC-1.4).
  const addressed = useRouterState({ select: (state) => addressWorkspace(state.location.pathname) })
  const workspace = addressed && workspaces.some((item) => item.id === addressed) ? addressed : ''
  const onBlueprints = useRouterState({ select: (state) => isBlueprintsPath(state.location.pathname) })
  const onBlueprintsRef = useRef(onBlueprints)
  useEffect(() => {
    onBlueprintsRef.current = onBlueprints
  }, [onBlueprints])
  const onCrates = useRouterState({ select: (state) => isCratesPath(state.location.pathname) })
  const onCratesRef = useRef(onCrates)
  useEffect(() => {
    onCratesRef.current = onCrates
  }, [onCrates])
  const onForum = useRouterState({ select: (state) => isForumPath(state.location.pathname) })
  const onForumRef = useRef(onForum)
  useEffect(() => {
    onForumRef.current = onForum
  }, [onForum])
  const switchWorkspace = useCallback(
    (id: string) => void navigate({ to: '/w/$workspaceId/', params: { workspaceId: id } }),
    [navigate],
  )
  useEffect(() => {
    if (workspace) writeStoredWorkspace(workspace)
  }, [workspace])
  // Every way to lose a workspace ends here, because each one takes it out of
  // the list: an archive in this tab, a list read, and a not-found answer.
  const listed = useRef(workspaces)
  useEffect(() => {
    const before = listed.current
    listed.current = workspaces
    for (const { id } of before) {
      if (!workspaces.some((item) => item.id === id)) forgetStoredWorkspace(id)
    }
  }, [workspaces])
  // Someone can archive the workspace while this tab shows it. A not-found
  // answer alone does not prove that, so it asks the list, and the page goes
  // only when a list that was read has no such workspace. Answers that arrive
  // during that read share it. A read asks once, because its own retry or a
  // timer can repeat it while nobody is there. It can ask again after the
  // workspace answered it, or after a notice said that something changed. An
  // archived workspace sends neither, so a person can always ask: each press
  // lets the next not-found answer read the list once more, whichever read it
  // comes from. The press does not make the other reads forget that they asked,
  // or a timer would ask again after the person has gone.
  const askedReads = useRef(new Set<string>())
  useEffect(() => {
    if (!workspace) return
    const asked = askedReads.current
    let reading = false
    let pressed = false
    const answered = (read: string, found: boolean) => {
      if (found) {
        asked.delete(read)
        return
      }
      const repeated = asked.has(read) && !pressed
      pressed = false
      asked.add(read)
      if (reading || repeated) return
      reading = true
      rereadWorkspaces(queryClient)
        .catch(() => undefined)
        .finally(() => {
          reading = false
        })
    }
    // The window hears a press first, before the request that it starts and
    // before a menu or a dialog can stop it.
    const press = () => {
      pressed = true
    }
    window.addEventListener('click', press, true)
    window.addEventListener('keydown', press, true)
    const stopReads = onWorkspaceRead((read) => {
      if (read.workspace === workspace) answered(read.path, read.found)
    })
    const stopCompanionReads = queryClient.getQueryCache().subscribe((event) => {
      if (event.type !== 'updated') return
      const { queryKey, queryHash } = event.query
      if (queryKey[1] !== workspace || !companionReads.includes(queryKey[0])) return
      if (event.action.type === 'success') answered(queryHash, true)
      if (event.action.type !== 'error') return
      const { error } = event.action as { error: unknown }
      if (error instanceof CompanionRequestError && error.code === 'workspace_not_found') answered(queryHash, false)
    })
    return () => {
      stopReads()
      stopCompanionReads()
      window.removeEventListener('click', press, true)
      window.removeEventListener('keydown', press, true)
      asked.clear()
    }
  }, [queryClient, workspace])
  // The workspace whose Board opens after an archive, or '' for the page
  // without one. The control that had the focus is gone by then, so the main
  // region takes it once the new address shows. It can take the focus only for
  // this moment, because page shortcuts read where the focus is.
  const mainRef = useRef<HTMLElement>(null)
  const [arrival, setArrival] = useState<string>()
  useEffect(() => {
    if (arrival === undefined || arrival !== addressed) return
    setArrival(undefined)
    const main = mainRef.current
    if (!main) return
    main.tabIndex = -1
    main.addEventListener('blur', () => main.removeAttribute('tabindex'), { once: true })
    main.focus()
  }, [addressed, arrival])
  const mayArchive = useCallback(
    (id: string, name: string) => {
      const identity = queryClient.getQueryState<CallerIdentity>(callerIdentityQueryOptions(id).queryKey)
      const list = queryClient.getQueryData<WorkspaceRecord[]>(['workspaces'])
      return (
        identity?.status === 'success' &&
        identity.data?.capabilities?.includes('manage_workspace') === true &&
        list?.find((item) => item.id === id)?.name === name &&
        addressWorkspace(router.history.location.pathname) === id
      )
    },
    [queryClient, router],
  )
  const archive = useCallback(
    async (id: string, name: string) => {
      const list = workspaceListQuery(queryClient)
      const result = await archiveWorkspace(id, name)
      // A sign-out or a new sign-in replaces the list's cache entry. The answer
      // then belongs to an earlier session and changes nothing here.
      if (result.kind !== 'archived' || !list || workspaceListQuery(queryClient) !== list) return result
      const [next] = await retireWorkspace(queryClient, id)
      // The person can have opened another page while the request ran.
      if (addressWorkspace(router.state.location.pathname) !== id) return result
      setArrival(next?.id ?? '')
      if (next) void navigate({ to: '/w/$workspaceId/', params: { workspaceId: next.id }, replace: true })
      else void navigate({ href: '/', replace: true })
      return result
    },
    [queryClient, navigate, router],
  )
  // Leaving a workspace, by the switcher, Back, or a typed address, removes
  // its cached entries. Removal cancels each entry's read, which aborts its
  // request and releases the activity queue, so the new workspace's first
  // read never waits for the previous one. The new page's own entries carry
  // its workspace and stay (component-web-dashboard, Shell and workspace
  // scoping).
  const previousWorkspace = useRef(workspace)
  useEffect(() => {
    const previous = previousWorkspace.current
    previousWorkspace.current = workspace
    if (!previous || previous === workspace) return
    queryClient.removeQueries({
      predicate: (query) => query.queryKey[0] !== 'workspaces' && query.queryKey[1] === previous,
    })
    // The unscoped creation right is read again, never carried across a
    // workspace change; it denies while the new read is pending.
    void queryClient.resetQueries({ queryKey: ['caller-identity', ''], exact: true })
  }, [queryClient, workspace])
  useEffect(() => {
    if (!workspace) return
    let disposed = false
    let refreshRunning = false
    let refreshIsCold = false
    let refreshPending = false
    let coldPending = false

    // One pass refreshes the active Board.
    // It has no timer: the workspace change stream starts it after each
    // change and each connect, and window focus starts it cold. Calls that
    // arrive while a pass is running coalesce into one follow-up pass, so no
    // trigger creates competing request loops (component-web-dashboard).
    const refreshActivity = async (cold: boolean, followUp: boolean) => {
      if (document.visibilityState !== 'visible') return
      if (refreshRunning) {
        // A change or connect may postdate the running pass's reads, so it
        // always queues a follow-up. Focus needs one only when the running
        // pass still carries conditional state.
        if (followUp || (cold && !refreshIsCold)) refreshPending = true
        // A connect clears the tags of older answers too, so its follow-up stays
        // cold even after a cold pass.
        if (cold && (followUp || !refreshIsCold)) coldPending = true
        return
      }
      refreshRunning = true
      let coldPass = cold
      do {
        refreshIsCold = coldPass
        refreshPending = false
        const queries = queryClient.getQueryCache().findAll({ queryKey: ['activity', workspace], type: 'active' })
        for (const query of queries) {
          // A read that already runs can predate this change, so let it settle
          // and then read again. The check and the fetch below have no wait
          // between them.
          while (boardLaneReadRunning(queryClient, query)) await query.promise?.catch(() => undefined)
          if (disposed) break
          // The person left this filter during the wait. Its successor reads
          // for itself.
          if (!query.isActive()) continue
          // This runs after every older read, so none can bring its tag back.
          if (coldPass) queryClient.setQueryData<BoardLanesSnapshot>(query.queryKey, boardLanesWithoutTag)
          try {
            await query.fetch()
          } catch {
            // Each query exposes its own error state to its consumer. One
            // failed representation must not prevent the others refreshing.
          }
        }
        coldPass = coldPending
        coldPending = false
      } while (refreshPending && !disposed && document.visibilityState === 'visible')
      refreshIsCold = false
      refreshRunning = false
    }

    const focusRefresh = () => void refreshActivity(true, false)
    window.addEventListener('focus', focusRefresh)
    // The change stream replaces the 15-second clock and the online and
    // visibility passes: it opens only while the tab is visible, and its
    // connect refresh runs the cold pass (component-web-dashboard, Workspace
    // change stream).
    const stopChanges = startWorkspaceChangeRefresh(queryClient, workspace, {
      refreshActivity: (cold) => {
        askedReads.current.clear()
        void refreshActivity(cold, true)
      },
      blueprintsActive: () => onBlueprintsRef.current,
      cratesActive: () => onCratesRef.current,
      forumActive: () => onForumRef.current,
    })
    return () => {
      disposed = true
      stopChanges()
      window.removeEventListener('focus', focusRefresh)
    }
  }, [queryClient, workspace])
  return (
    <WorkspaceContext.Provider value={{ workspace, switchWorkspace, archiveWorkspace: archive, mayArchive, mainRef }}>
      {children}
    </WorkspaceContext.Provider>
  )
}

// Navigation inside the narrow-viewport drawer closes the drawer once it has
// done its job; on desktop the same items render in place and this is a no-op.
const ShellNavContext = createContext<{ closeDrawer: () => void }>({ closeDrawer: () => {} })

// The narrow-viewport shell: a slim bar carrying the workspace name, the
// count of decisions and feedback linking to the Inbox, and the menu that
// opens the rail and sidebar as a drawer.
function MobileNav({ signOutRequest }: { signOutRequest: SignOutRequest }) {
  const [open, setOpen] = useState(false)
  const { workspace: selected } = useWorkspaceSelection()
  const { data: workspaces } = useQuery({
    queryKey: ['workspaces'],
    queryFn: fetchWorkspaces,
  })
  const { data: proposals } = usePendingProposals()
  const operatorDecisions = proposals?.attention?.operator_decisions ?? 0
  const currentName = workspaces?.find((item) => item.id === selected)?.name ?? 'Conveyor'
  const close = () => setOpen(false)
  // A failure can arrive while no sidebar shows it. The session can still be
  // alive then, so the page says so until a sidebar does.
  const showFailure = signOutRequest.status === 'failed' && !signOutRequest.seen && !(open && selected)
  return (
    <>
      <header className="flex h-11 shrink-0 items-center gap-2 border-b border-border bg-rail px-2">
        <Button variant="ghost" size="icon" aria-label="Open navigation" onClick={() => setOpen(true)}>
          <Menu />
        </Button>
        <p className="min-w-0 flex-1 truncate text-sm font-semibold tracking-tight">{currentName}</p>
        {selected && operatorDecisions > 0 && (
          <Link
            to="/w/$workspaceId/inbox"
            params={{ workspaceId: selected }}
            aria-label={`${operatorDecisions} ${operatorDecisions === 1 ? 'item' : 'items'} waiting in the Inbox`}
          >
            <Badge variant="attention">{operatorDecisions}</Badge>
          </Link>
        )}
      </header>
      {showFailure && (
        <p role="alert" className="shrink-0 border-b border-border bg-failure-soft px-3 py-2 text-sm text-failure">
          {signOutFailure}
        </p>
      )}
      {open && (
        <ShellNavContext.Provider value={{ closeDrawer: close }}>
          {/* Rail plus sidebar at their desktop widths, so the drawer
              reads exactly like the columns it stands in for. */}
          <Sheet onClose={close} label="Navigation" side="left" width="w-auto max-w-[90vw]">
            <div className="flex min-h-0 flex-1">
              <IconRail />
              {selected && <NavSidebar className="min-w-0 shrink border-r-0" signOutRequest={signOutRequest} />}
            </div>
          </Sheet>
        </ShellNavContext.Provider>
      )}
    </>
  )
}

// The rail is the workspace switcher (component-web-dashboard: workspace context is explicit
// everywhere): one initials tile per workspace, "+" creates a new one when the
// caller's own creation right allows it.
function IconRail() {
  const { closeDrawer } = useContext(ShellNavContext)
  const canCreateWorkspaces = useCanCreateWorkspaces()
  const { workspace: selected, switchWorkspace } = useWorkspaceSelection()
  const { data: workspaces } = useQuery({
    queryKey: ['workspaces'],
    queryFn: fetchWorkspaces,
  })
  // A switch opens the chosen workspace's Board as a new history entry, so an
  // open task sheet cannot outlive its workspace and Back returns to the
  // address shown before the switch (req-workspace-addresses AC-1.5).
  const switchTo = (id: string) => {
    switchWorkspace(id)
    closeDrawer()
  }
  return (
    <nav aria-label="Workspaces" className="flex w-13 shrink-0 flex-col items-center bg-rail py-2.5">
      <div className="flex min-h-0 w-full flex-1 flex-col items-center gap-2 overflow-y-auto py-1">
        {(workspaces ?? []).map((item) => (
          <button
            key={item.id}
            type="button"
            title={item.name}
            aria-label={`Switch to ${item.name}`}
            aria-current={item.id === selected ? 'true' : undefined}
            onClick={() => switchTo(item.id)}
            className={cn(
              'grid size-8 shrink-0 place-items-center rounded-lg text-xs font-medium transition-[background-color,color,box-shadow] duration-150 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary',
              item.id === selected
                ? 'bg-workspace-active text-workspace-active-foreground shadow-xs ring-1 ring-workspace-active-ring'
                : 'bg-workspace-tile text-workspace-tile-foreground hover:bg-workspace-tile-hover hover:text-foreground',
            )}
          >
            {initials(item.name || item.id)}
          </button>
        ))}
        {canCreateWorkspaces && (
          <Link
            to="/workspaces/new"
            title="Add workspace"
            aria-label="Add workspace"
            onClick={closeDrawer}
            className="grid size-8 shrink-0 place-items-center rounded-lg text-workspace-tile-foreground transition-colors hover:bg-workspace-tile hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
          >
            <Plus className="size-4" aria-hidden="true" />
          </Link>
        )}
      </div>
    </nav>
  )
}

function initials(name: string) {
  const parts = name.split(/[\s_-]+/).filter(Boolean)
  if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase()
  return name.slice(0, 2).toUpperCase()
}

function NavSidebar({ className, signOutRequest }: { className?: string; signOutRequest: SignOutRequest }) {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const { workspace: selected } = useWorkspaceSelection()
  const { data: workspaces } = useQuery({
    queryKey: ['workspaces'],
    queryFn: fetchWorkspaces,
  })
  const { data: workspace } = useWorkspace()
  const { data: proposals } = usePendingProposals()
  // The bounded pending-proposals projection owns the workspace's count of
  // Inbox decisions and feedback reports together. Reading it here avoids
  // mounting a second unfiltered query beside the Board's filter-keyed
  // activity request. Inbox is the only primary-navigation entry with a badge:
  // a pending document proposal is already one of these items, and its
  // per-document signal lives on the document's own attention surface.
  const operatorDecisions = proposals?.attention?.operator_decisions ?? 0

  const currentName = workspaces?.find((item) => item.id === selected)?.name ?? workspace?.workspace ?? 'Conveyor'
  const signOut = useMutation({
    mutationFn: signOutDashboardSession,
    // Without a network the request fails at once and says so. By default it
    // would wait and end the session later, when nobody expects it.
    networkMode: 'always',
    // Only an accepted sign-out clears the browser. After a failed one the
    // session can still be alive, and the sign-in page would hide that.
    onSuccess: () => {
      localStorage.removeItem('conveyor-workspace')
      queryClient.clear()
      void navigate({ to: '/sign-in' })
    },
    onError: signOutRequest.fail,
  })
  const { status: signOutStatus, markSeen } = signOutRequest
  // Closing the drawer afterwards does not bring the failure back on the page.
  useEffect(() => {
    if (signOutStatus === 'failed') markSeen()
  }, [signOutStatus, markSeen])
  const footer = useRef<HTMLDivElement>(null)
  const awaitingSignOut = useRef(false)
  // The browser takes the focus from a button that becomes disabled. After a
  // failure it goes back for the retry, unless the person moved to another
  // control. The page and the drawer hold the button, so they are no control.
  useEffect(() => {
    const failed = awaitingSignOut.current && signOutStatus === 'failed'
    awaitingSignOut.current = signOutStatus === 'pending'
    const button = footer.current?.querySelector<HTMLButtonElement>('[data-sign-out]')
    if (failed && button && (document.activeElement?.contains(button) ?? true)) button.focus()
  }, [signOutStatus])

  return (
    <nav className={cn('flex w-52 shrink-0 flex-col bg-rail', className)} aria-label="Primary">
      <div className="flex h-[52px] shrink-0 items-center px-3.5">
        <p className="truncate text-sm font-semibold tracking-tight">{currentName}</p>
      </div>
      <div className="flex-1 space-y-px overflow-y-auto px-2">
        <NavItem to="/w/$workspaceId/" icon={Kanban} label="Tasks" />
        {/* Directly after Tasks (req-operator-next-action AC-6.4). */}
        <NavItem to="/w/$workspaceId/crates" icon={Package} label="Crates" />
        <NavItem to="/w/$workspaceId/inbox" icon={Inbox} label="Inbox">
          {operatorDecisions > 0 && <Badge variant="attention">{operatorDecisions}</Badge>}
        </NavItem>
        <NavItem to="/w/$workspaceId/workspace" icon={FolderGit2} label="Workspace" />
        <NavItem to="/w/$workspaceId/requirements" icon={Workflow} label="Requirements" />
        <NavItem to="/w/$workspaceId/system-design" icon={FileCode2} label="System Design" />
        {/* Directly after System Design (req-document-operating-surfaces
            AC-4.2). It carries no badge: Inbox is the only badged entry. */}
        <NavItem to="/w/$workspaceId/decisions" icon={Scale} label="Decisions" />
        {/* After Decisions and before Monitor. It carries no badge or count,
            even when a mention arrives: Inbox stays the only badged entry
            (req-forum AC-6.1; req-document-operating-surfaces AC-4.3). */}
        <NavItem to="/w/$workspaceId/forum" icon={MessagesSquare} label="Forum" />
        {/* Exactly the accepted operating surfaces, and no others
            (req-document-operating-surfaces REQ-4, AC-4.1). Planning and
            Blueprint history are parked, not retired: their routes stay
            mounted for deep links, the blueprint anchor redirect
            (component-web-task-surfaces) is untouched, and blueprint history reaches through
            task detail — only these two entries left the sidebar. */}
        <NavItem to="/w/$workspaceId/monitor" icon={Activity} label="Monitor" />
        <NavItem to="/w/$workspaceId/settings" icon={Settings} label="Settings" />
      </div>
      <div ref={footer} className="flex items-center gap-1 p-2">
        <ThemeSwitcher />
        {/* Before the button, so the retry stays under the pointer. */}
        {signOutStatus === 'failed' && (
          <p role="alert" className="min-w-0 flex-1 text-xs leading-4 text-failure">
            {signOutFailure}
          </p>
        )}
        <Button
          variant="ghost"
          size="icon"
          title="Sign out"
          data-sign-out
          aria-label={signOutStatus === 'pending' ? 'Signing out…' : 'Sign out'}
          disabled={signOutStatus === 'pending'}
          onClick={() => {
            if (signOutRequest.begin()) signOut.mutate()
          }}
        >
          <LogOut />
        </Button>
      </div>
    </nav>
  )
}

function ThemeSwitcher() {
  const { choice, setChoice } = useTheme()
  return (
    <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-xs text-muted transition-colors hover:bg-rail-raised hover:text-foreground">
      <SunMoon className="size-3.5 shrink-0" aria-hidden="true" />
      <select
        aria-label="Theme"
        value={choice}
        onChange={(event) => setChoice(event.target.value as typeof choice)}
        className="min-w-0 flex-1 cursor-pointer appearance-none rounded-sm bg-transparent text-xs outline-none focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary [&>option]:bg-card [&>option]:text-foreground"
      >
        <option value="light">Light</option>
        <option value="dark">Dark</option>
        <option value="system">System</option>
      </select>
    </label>
  )
}

type NavTarget =
  | '/w/$workspaceId/'
  | '/w/$workspaceId/crates'
  | '/w/$workspaceId/inbox'
  | '/w/$workspaceId/workspace'
  | '/w/$workspaceId/requirements'
  | '/w/$workspaceId/system-design'
  | '/w/$workspaceId/decisions'
  | '/w/$workspaceId/forum'
  | '/w/$workspaceId/monitor'
  | '/w/$workspaceId/settings'

// Every entry names the workspace of the page that renders it
// (req-workspace-addresses AC-1.2).
function NavItem({
  to,
  icon: Icon,
  label,
  exact,
  children,
}: {
  to: NavTarget
  icon: LucideIcon
  label: string
  exact?: boolean
  children?: ReactNode
}) {
  const { workspace } = useWorkspaceSelection()
  const pathname = useRouterState({ select: (state) => workspacePagePath(state.location.pathname) })
  const { closeDrawer } = useContext(ShellNavContext)
  const page = workspacePagePath(to)
  // The board stays highlighted while any of its overlays (task sheet, full
  // page) is open (req-operator-next-action AC-6.10). `/tasks` itself only
  // redirects to the Board (AC-6.3).
  const active =
    page === '/'
      ? pathname === '/' || pathname.startsWith('/tasks/')
      : exact
        ? pathname === page
        : pathname === page || pathname.startsWith(`${page}/`)
  return (
    <Link
      to={to}
      params={{ workspaceId: workspace }}
      // The router's own aria-current must agree with the highlight above:
      // without this, a prefix match could announce another entry as the
      // current page while the Board is the surface actually showing.
      // The Board's `/w/<id>/` is a path prefix of every workspace page, so
      // it is matched exactly, as `/` was.
      activeOptions={exact || page === '/' ? { exact: true } : undefined}
      onClick={closeDrawer}
      className={`flex items-center gap-2 rounded-md px-2 py-1.5 text-sm transition-colors pointer-coarse:py-2.5 ${
        active
          ? 'bg-rail-raised font-medium text-foreground'
          : 'text-muted hover:bg-rail-raised/60 hover:text-foreground'
      }`}
    >
      <Icon className="size-4 shrink-0" />
      <span className="flex-1 truncate">{label}</span>
      {children}
    </Link>
  )
}
