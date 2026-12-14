import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams, useSearch } from '@tanstack/react-router'
import { ArrowLeft, MessagesSquare, Plus, Settings2 } from 'lucide-react'
import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useState, useSyncExternalStore } from 'react'
import { callerIdentityQueryOptions, useWorkspaceSelection } from '../components/app-shell'
import { NewThreadDialog, useRecoveryLock } from '../components/forum/composer'
import { SubforumDialog, type SubforumDialogMode } from '../components/forum/subforum-dialog'
import { ThreadDetail } from '../components/forum/thread-detail'
import { SubforumRail, ThreadList } from '../components/forum/thread-list'
import { Button } from '../components/ui/button'
import { ErrorState } from '../components/ui/error-state'
import { PageHeader } from '../components/ui/page-header'
import { Skeleton } from '../components/ui/skeleton'
import {
  type ForumScope,
  type ForumThreadFilters,
  fetchForumAgents,
  fetchForumMembers,
  fetchForumSubforums,
  fetchForumThreads,
  forumKeys,
  forumRefusal,
  forumScopeKey,
  onForumAccessRefusal,
  isCurrentForumScope,
  pagingProgress,
  scoped,
  setCurrentForumScope,
} from '../lib/forum'
import type { ForumThreadState, WorkspaceCapability } from '../lib/types'
import { useMediaQuery, wideLayoutQuery } from '../lib/use-media-query'

// The Workspace Forum (req-forum REQ-6, AC-6.1 to AC-6.4; component-forum v2;
// component-web-dashboard v69). People discuss here; nothing here changes a
// task or a document. Only an explicit Create Task request starts intake,
// and Copy planning brief needs its own click (DEC-170(1), (5), (6)).

export interface ForumSearch {
  subforum?: string
  threadState?: ForumThreadState
  unread?: boolean
}

const threadStates = new Set<ForumThreadState>(['open', 'resolved', 'archived'])

export function validateForumSearch(search: Record<string, unknown>): ForumSearch {
  const subforum = typeof search.subforum === 'string' ? search.subforum : ''
  const state =
    typeof search.threadState === 'string' && threadStates.has(search.threadState as ForumThreadState)
      ? search.threadState
      : ''
  return {
    // A served sub-forum ID is 1 to 128 bytes; anything else selects All.
    subforum: subforum && new TextEncoder().encode(subforum).length <= 128 ? subforum : undefined,
    threadState: (state || undefined) as ForumThreadState | undefined,
    unread: search.unread === true || search.unread === 'true' ? true : undefined,
  }
}

const forumFraming = 'Forum posts are discussion. They do not change tasks or documents.'

// What the caller may do here, from the served capability list of a
// successful identity read (component-web-dashboard invariants 9 to 11). A
// refused act hides every act until a new identity read arrives.
type ForumAccess = {
  scope: ForumScope
  // Reads, read marks, and your own subscription.
  view: boolean
  participate: boolean
  moderate: boolean
  graduate: boolean
  manage: boolean
}

const ForumAccessContext = createContext<ForumAccess | null>(null)

export function useForumAccess() {
  const access = useContext(ForumAccessContext)
  if (!access) throw new Error('useForumAccess outside the Forum page')
  return access
}

// The access barrier after a refusal, kept outside the Forum view so it
// survives the view unmounting (an identity error shows the page's error
// state) and mounting again. A refusal for a caller in a workspace hides
// every act until the server answers an identity read for that workspace
// after the refusal; a value the page writes into the cache, such as a
// display-name save, is not a read (plan "Approach": recheck identity
// explicitly before restoring acts).
const refusedAtByCaller = new Map<string, number>()
const identityReadAt = new Map<string, number>()
const barrierListeners = new Set<() => void>()
let barrierVersion = 0

function barrierChanged() {
  barrierVersion += 1
  for (const listener of barrierListeners) listener()
}

function subscribeBarrier(listener: () => void) {
  barrierListeners.add(listener)
  return () => {
    barrierListeners.delete(listener)
  }
}

function callerKey(scope: ForumScope) {
  return JSON.stringify([scope.workspace, scope.callerId])
}

function accessBlocked(scope: ForumScope) {
  const refusedAt = refusedAtByCaller.get(callerKey(scope))
  return refusedAt !== undefined && (identityReadAt.get(scope.workspace) ?? 0) <= refusedAt
}

// Records every identity answer the server sent for the workspace.
function useIdentityReads(workspace: string) {
  const queryClient = useQueryClient()
  useEffect(() => {
    if (!workspace) return
    const queryKey = JSON.stringify(callerIdentityQueryOptions(workspace).queryKey)
    return queryClient.getQueryCache().subscribe((event) => {
      if (event.type !== 'updated' || event.action.type !== 'success' || event.action.manual) return
      if (JSON.stringify(event.query.queryKey) !== queryKey) return
      identityReadAt.set(workspace, event.query.state.dataUpdatedAt)
      barrierChanged()
    })
  }, [queryClient, workspace])
}

export function ForumPage() {
  const { workspace } = useWorkspaceSelection()
  const identity = useQuery({ ...callerIdentityQueryOptions(workspace), enabled: Boolean(workspace) })
  useIdentityReads(workspace)
  if (!workspace || identity.status === 'pending') {
    return (
      <ForumFrame>
        <div className="space-y-2 p-4" aria-busy="true">
          <Skeleton className="h-6 w-1/3" />
          <Skeleton className="h-16 w-full" />
        </div>
      </ForumFrame>
    )
  }
  const capabilities = identity.status === 'success' ? (identity.data.capabilities ?? []) : []
  if (identity.status !== 'success' || !identity.data.id || !capabilities.includes('view_workspace')) {
    return (
      <ForumFrame>
        <ErrorState
          title="You cannot open the Forum"
          error={identity.error}
          fallback="You cannot open this workspace or use this action."
          onRetry={() => void identity.refetch()}
          retrying={identity.isFetching}
        />
      </ForumFrame>
    )
  }
  // Keyed by workspace and account: a change of either starts the page from
  // nothing, so no draft, dialog, or answer of the earlier scope survives.
  const callerId = identity.data.id
  return <ForumScopeView key={JSON.stringify([workspace, callerId])} scope={{ workspace, callerId }} />
}

function ForumFrame({ children, actions }: { children: React.ReactNode; actions?: React.ReactNode }) {
  return (
    <div className="flex h-full min-h-0 flex-col">
      <PageHeader title="Forum" description={forumFraming}>
        {actions}
      </PageHeader>
      {children}
    </div>
  )
}

// The scope that a Forum page last showed, per QueryClient, so an account
// change in the same workspace drops the earlier account's entries.
const lastScopes = new WeakMap<object, ForumScope>()

function ForumScopeView({ scope }: { scope: ForumScope }) {
  const queryClient = useQueryClient()
  // Set before any read starts and cleared when the page leaves, so a late
  // answer of another scope is dropped (lib/forum.ts scoped()).
  useLayoutEffect(() => {
    const previous = lastScopes.get(queryClient)
    if (previous && (previous.workspace !== scope.workspace || previous.callerId !== scope.callerId)) {
      queryClient.removeQueries({ queryKey: forumScopeKey(previous) })
    }
    lastScopes.set(queryClient, scope)
    setCurrentForumScope(queryClient, scope)
    return () => {
      if (isCurrentForumScope(queryClient, scope)) setCurrentForumScope(queryClient, undefined)
    }
  }, [queryClient, scope])
  const access = useScopedAccess(scope)
  return (
    <ForumAccessContext.Provider value={access}>
      <ForumLayout />
    </ForumAccessContext.Provider>
  )
}

function useScopedAccess(scope: ForumScope): ForumAccess {
  const queryClient = useQueryClient()
  const identity = useQuery({ ...callerIdentityQueryOptions(scope.workspace), enabled: true })
  // Acts return after a refusal only once the server answered an identity
  // read sent after it (the barrier above). A view that mounts while the
  // barrier holds reads the identity again at once.
  useSyncExternalStore(subscribeBarrier, () => barrierVersion)
  const blocked = accessBlocked(scope)
  useEffect(() => {
    if (accessBlocked(scope)) {
      void queryClient.refetchQueries({ queryKey: callerIdentityQueryOptions(scope.workspace).queryKey, exact: true })
    }
  }, [queryClient, scope])
  const fresh = !blocked
  const usable = identity.status === 'success' && identity.data.id === scope.callerId && fresh
  const capabilities = usable ? (identity.data.capabilities ?? []) : []
  const has = (capability: WorkspaceCapability) => capabilities.includes(capability)
  // The one access handler: every Forum read and write that the server
  // refuses with workspace_not_found reaches it through lib/forum.ts. It hides
  // every act at once and starts a new identity read; refetchQueries cancels
  // an identity read already in flight, so acts return only on an answer to a
  // read sent after the refusal. It is registered in a layout effect, which
  // runs before any child read starts, so even the first list, rail, or
  // thread read reaches it. The refusal time is the newest identity answer in
  // the cache, not the one last shown, so an answer stored before the refusal
  // never restores acts when it renders after it.
  useLayoutEffect(
    () =>
      onForumAccessRefusal(scope, () => {
        if (!isCurrentForumScope(queryClient, scope)) return
        const queryKey = callerIdentityQueryOptions(scope.workspace).queryKey
        // The newest identity answer in the cache; only a server answer after
        // it, to a read sent after the refusal, restores acts.
        refusedAtByCaller.set(
          callerKey(scope),
          Math.max(queryClient.getQueryState(queryKey)?.dataUpdatedAt ?? 0, identityReadAt.get(scope.workspace) ?? 0),
        )
        barrierChanged()
        void queryClient.refetchQueries({ queryKey, exact: true })
      }),
    [queryClient, scope],
  )
  return {
    scope,
    view: has('view_workspace'),
    participate: has('view_workspace') && has('forum_participate'),
    moderate: has('view_workspace') && has('forum_moderate'),
    graduate: has('view_workspace') && has('forum_moderate') && has('create_tasks'),
    manage: has('view_workspace') && has('manage_workspace'),
  }
}

function ForumLayout() {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const wide = useMediaQuery(wideLayoutQuery)
  const params = useParams({ strict: false }) as { threadId?: string }
  const threadId = params.threadId
  const search = useSearch({ strict: false }) as ForumSearch
  const [newThread, setNewThread] = useState(false)
  const newThreadRecovery = useRecoveryLock()
  const [subforumDialog, setSubforumDialog] = useState<SubforumDialogMode | undefined>(undefined)

  const subforums = useQuery({
    queryKey: forumKeys.subforums(scope),
    queryFn: ({ signal }) => scoped(queryClient, scope, () => fetchForumSubforums(scope.workspace, signal)),
    retry: false,
  })
  const activeSubforums = subforums.data ?? []
  // A selection the active rail no longer holds, such as an archived
  // sub-forum, returns to All.
  const selected = search.subforum
  const selectionGone =
    Boolean(selected) && subforums.isSuccess && !activeSubforums.some((item) => item.id === selected)
  useEffect(() => {
    if (!selectionGone) return
    void navigate({
      to: threadId ? '/w/$workspaceId/forum/$threadId' : '/w/$workspaceId/forum',
      params: { workspaceId: scope.workspace, threadId },
      search: { ...search, subforum: undefined },
      replace: true,
    })
  }, [navigate, selectionGone, threadId, scope.workspace, search])

  const filters: ForumThreadFilters = useMemo(
    () => ({ subforumId: selectionGone ? undefined : selected, state: search.threadState, unreadOnly: search.unread }),
    [selected, selectionGone, search.threadState, search.unread],
  )
  const threads = useInfiniteQuery({
    queryKey: forumKeys.threads(scope, filters),
    queryFn: ({ pageParam, signal }) =>
      scoped(queryClient, scope, () => fetchForumThreads(scope.workspace, filters, pageParam, signal)),
    initialPageParam: 0,
    getNextPageParam: (_last, pages) =>
      pagingProgress(pages.map((page) => ({ page: page.page, offset: page.offset, rows: page.threads }))).next,
    retry: false,
  })

  // The mention rosters load once someone who may post opens the page.
  const members = useQuery({
    queryKey: forumKeys.members(scope),
    queryFn: ({ signal }) => scoped(queryClient, scope, () => fetchForumMembers(scope.workspace, signal)),
    enabled: access.participate,
    staleTime: 5 * 60_000,
    retry: false,
  })
  const agents = useQuery({
    queryKey: forumKeys.agents(scope),
    queryFn: ({ signal }) => scoped(queryClient, scope, () => fetchForumAgents(scope.workspace, signal)),
    enabled: access.participate,
    staleTime: 5 * 60_000,
    retry: false,
  })
  const rosterError = members.error ?? agents.error
  const rosters = {
    members: members.data ?? [],
    agents: agents.data ?? [],
    problem: rosterError ? forumRefusal(rosterError).message : undefined,
  }
  // A form closes when its act leaves with the caller's access, and does not
  // come back by itself when access returns (Web invariant 11).
  useEffect(() => {
    if (!access.participate) setNewThread(false)
  }, [access.participate])
  useEffect(() => {
    if (!access.manage) setSubforumDialog(undefined)
  }, [access.manage])

  const listColumn = (
    <div className="flex min-h-0 min-w-0 flex-col lg:w-[22rem] lg:shrink-0 lg:border-r lg:border-border">
      <ThreadList
        threads={threads}
        subforums={activeSubforums}
        filters={filters}
        selectedThreadId={threadId}
        search={search}
      />
    </div>
  )
  const showList = wide || !threadId
  const actions = (
    <>
      {access.manage && (
        <Button variant="secondary" size="sm" onClick={() => setSubforumDialog({ kind: 'create' })}>
          <Settings2 aria-hidden="true" />
          Add sub-forum
        </Button>
      )}
      {access.participate && (
        <Button size="sm" disabled={activeSubforums.length === 0} onClick={() => setNewThread(true)}>
          <Plus aria-hidden="true" />
          New thread
        </Button>
      )}
    </>
  )
  return (
    <ForumFrame actions={actions}>
      {/* The header shows this sentence from the xl width; below it, here. */}
      <p className="border-b border-border bg-surface px-4 py-2 text-xs text-muted xl:hidden">{forumFraming}</p>
      <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-y-auto lg:flex-row lg:overflow-hidden">
        {showList && (
          <SubforumRail
            subforums={subforums}
            selected={filters.subforumId}
            search={search}
            onEdit={access.manage ? (subforum) => setSubforumDialog({ kind: 'edit', subforum }) : undefined}
            onArchive={access.manage ? (subforum) => setSubforumDialog({ kind: 'archive', subforum }) : undefined}
          />
        )}
        {showList && listColumn}
        {threadId ? (
          <section aria-label="Thread" className="flex min-h-0 min-w-0 flex-1 flex-col lg:overflow-y-auto">
            {!wide && (
              <div className="border-b border-border px-4 py-2">
                <Link
                  to="/w/$workspaceId/forum"
                  params={{ workspaceId: scope.workspace }}
                  search={search}
                  className="inline-flex items-center gap-1 text-sm text-muted hover:text-foreground"
                >
                  <ArrowLeft className="size-3.5" aria-hidden="true" />
                  Back to threads
                </Link>
              </div>
            )}
            <ThreadDetail key={threadId} threadId={threadId} subforums={activeSubforums} rosters={rosters} />
          </section>
        ) : (
          wide && (
            <div className="hidden min-w-0 flex-1 place-items-center p-6 text-center lg:grid">
              <div className="max-w-sm">
                <MessagesSquare aria-hidden="true" className="mx-auto size-5 text-faint" />
                <p className="mt-2 text-sm text-muted">Choose a thread to read it.</p>
              </div>
            </div>
          )
        )}
      </div>
      {newThread && access.participate && (
        <NewThreadDialog
          subforums={activeSubforums}
          defaultSubforumId={filters.subforumId}
          rosters={rosters}
          recovery={newThreadRecovery}
          onClose={() => setNewThread(false)}
          onCreated={(thread) => {
            setNewThread(false)
            if (!isCurrentForumScope(queryClient, scope)) return
            void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(scope), 'threads'] })
            void navigate({
              to: '/w/$workspaceId/forum/$threadId',
              params: { workspaceId: scope.workspace, threadId: thread.id },
              search,
            })
          }}
        />
      )}
      {subforumDialog && (
        <SubforumDialog
          mode={subforumDialog}
          onClose={() => setSubforumDialog(undefined)}
          onDone={() => {
            setSubforumDialog(undefined)
            if (!isCurrentForumScope(queryClient, scope)) return
            void queryClient.invalidateQueries({ queryKey: forumKeys.subforums(scope) })
            void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(scope), 'threads'] })
          }}
        />
      )}
    </ForumFrame>
  )
}
