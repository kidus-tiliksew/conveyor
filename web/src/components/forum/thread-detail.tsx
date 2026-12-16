import { type InfiniteData, useInfiniteQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Bell, BellOff, Bot, User } from 'lucide-react'
import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { ForumRequestError } from '../../lib/api'
import {
  authorView,
  bodyMentions,
  type ForumRefusal,
  fetchForumSubscription,
  fetchForumThread,
  forumBounds,
  forumKeys,
  forumRefusal,
  forumScopeKey,
  isCurrentForumScope,
  linkDestination,
  linkKindLabels,
  linkRelationLabels,
  markForumThreadRead,
  mergeById,
  nextForumSequence,
  pageMemory,
  pagingProgress,
  postForumComment,
  readAgainAfterLostAnswer,
  scoped,
  setForumSubscription,
  threadMemoryKey,
} from '../../lib/forum'
import type {
  ForumAgent,
  ForumAuthor,
  ForumLink,
  ForumMember,
  ForumMention,
  ForumSubforum,
  ForumSubscriptionState,
  ForumThreadState,
} from '../../lib/types'
import { useForumAccess } from '../../pages/forum'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { CopyButton } from '../ui/copy-button'
import { ErrorState } from '../ui/error-state'
import { Skeleton } from '../ui/skeleton'
import { CommentTree } from './comment-tree'
import { Composer, RefusalFields, RefusalNote } from './composer'
import {
  type LinkFocus,
  LinkRemoveButton,
  type LinkTarget,
  ModerationBar,
  useLinkRemoval,
  useLinkTargets,
} from './moderation'
import { PostMarkdown } from './post-markdown'

export const stateLabels: Record<ForumThreadState, string> = {
  open: 'Open',
  resolved: 'Resolved',
  archived: 'Archived',
}

type ForumThreadDetailView = Awaited<ReturnType<typeof fetchForumThread>>

// The people and agents to mention, and the message of a refused or failed
// read of either list.
export type Rosters = { members: ForumMember[]; agents: ForumAgent[]; problem?: string }

export function RelativeTime({ value }: { value: string }) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return null
  return (
    <time dateTime={value} title={date.toLocaleString()}>
      {date.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })}{' '}
      {date.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })}
    </time>
  )
}

// A person and a Companion agent look different: each post names its kind,
// and an agent shows its handle and its connection's name (component-forum
// invariant 4; req-forum AC-6.2). The author comes only from the record.
export function AuthorBadge({ author }: { author: ForumAuthor }) {
  const view = authorView(author)
  return (
    <span className="inline-flex min-w-0 flex-wrap items-center gap-1.5" data-author-kind={view.kind}>
      <Badge variant={view.kind === 'agent' ? 'accent' : 'default'}>
        {view.kind === 'agent' ? <Bot aria-hidden="true" /> : <User aria-hidden="true" />}
        {view.badge}
      </Badge>
      <span className="min-w-0 text-sm font-medium [overflow-wrap:anywhere]">{view.name}</span>
      {view.detail && <span className="min-w-0 text-xs text-faint [overflow-wrap:anywhere]">{view.detail}</span>}
    </span>
  )
}

// A post body as Markdown with the mentions the server resolved. The text box
// above a long thread renders on each key, so a post whose record did not
// change is not parsed again.
export const PostBody = memo(function PostBody({
  body,
  mentionedUsers,
  mentionedHandles,
}: {
  body: string
  mentionedUsers: ForumMention[]
  mentionedHandles: string[]
}) {
  const mentions = useMemo(
    () => bodyMentions(body, mentionedUsers ?? [], mentionedHandles ?? []),
    [body, mentionedUsers, mentionedHandles],
  )
  return <PostMarkdown body={body} mentions={mentions} />
})

// The Links section: one row for each target, whatever number of stored links
// name it. It stays mounted while its thread is open, so it can hold the
// refusal of a removal whose row is gone and move the focus when a row goes.
function ThreadLinks({
  threadId,
  links,
  requestSeq,
  archived,
}: {
  threadId: string
  links: ForumLink[]
  requestSeq: number
  archived: boolean
}) {
  const { moderate } = useForumAccess()
  const targets = useLinkTargets(threadId, links, requestSeq)
  const heading = useRef<HTMLHeadingElement>(null)
  const [focus] = useState<LinkFocus>(() => ({ buttons: new Map() }))
  const order = useRef<string[]>([])
  // When the focused remove control goes away with its row, the focus moves to
  // the next remove control, or to the heading. Focus that the person already
  // moved stays where it is.
  useLayoutEffect(() => {
    if (focus.lostFocus !== undefined) {
      const after = order.current.slice(order.current.indexOf(focus.lostFocus) + 1)
      focus.lostFocus = undefined
      const next = after.find((key) => focus.buttons.has(key))
      ;(next === undefined ? heading.current : focus.buttons.get(next))?.focus()
    }
    order.current = targets.map((target) => target.key)
  })
  if (targets.length === 0 && !moderate) return null
  return (
    <section aria-label="Links" className="min-w-0">
      <h3 ref={heading} tabIndex={-1} className="text-xs font-medium uppercase tracking-wide text-faint">
        Links
      </h3>
      {!targets.some((target) => target.group) && <p className="py-1 text-sm text-muted">No links yet.</p>}
      {targets.length > 0 && (
        <ul className="divide-y divide-border">
          {targets.map((target) => (
            <LinkRow
              key={target.key}
              threadId={threadId}
              target={target}
              removable={moderate && !archived}
              focus={focus}
            />
          ))}
        </ul>
      )}
    </section>
  )
}

// One target of a thread's links. A task, document, or decision opens its page
// in the same workspace. A report or a file shows its type and its exact
// reference to copy, with no destination (plan approval answer 3).
function LinkRow({
  threadId,
  target,
  removable,
  focus,
}: {
  threadId: string
  target: LinkTarget
  removable: boolean
  focus: LinkFocus
}) {
  const { scope } = useForumAccess()
  const removal = useLinkRemoval(threadId, target)
  const { first: link, group } = target
  const destination = linkDestination(link)
  const label = linkKindLabels[link.target_kind] ?? link.target_kind
  const note = (
    <RefusalNote
      refusal={removal.refusal}
      onRefresh={removal.refresh}
      refreshing={removal.refreshing}
      readRefusal={removal.readRefusal}
    />
  )
  // The links are gone and only the answer of their removal is left to show.
  if (!group) {
    if (!removal.refusal) return null
    return (
      <li className="flex min-w-0 flex-wrap items-center gap-2 py-1 text-sm">
        <code className="min-w-0 font-mono text-xs [overflow-wrap:anywhere]">{link.target_ref}</code>
        {note}
      </li>
    )
  }
  return (
    <li className="flex min-w-0 flex-wrap items-center gap-2 py-1 text-sm">
      <Badge variant="outline">{label}</Badge>
      {destination ? (
        <Link
          {...destination}
          params={{ workspaceId: scope.workspace, ...('params' in destination ? destination.params : {}) }}
          className="min-w-0 font-mono text-xs text-primary underline-offset-2 hover:underline [overflow-wrap:anywhere]"
        >
          {link.target_ref}
        </Link>
      ) : (
        <span className="inline-flex min-w-0 items-center gap-1">
          <code className="min-w-0 rounded bg-raised px-1 font-mono text-xs [overflow-wrap:anywhere]">
            {link.target_ref}
          </code>
          <CopyButton value={link.target_ref} label={`Copy ${label.toLowerCase()} reference`} />
        </span>
      )}
      {group.relations.map((relation) => (
        <span key={relation} className="text-xs text-faint">
          {linkRelationLabels[relation] ?? relation}
        </span>
      ))}
      {removable && <LinkRemoveButton target={target} busy={removal.busy} onRemove={removal.remove} focus={focus} />}
      {note}
    </li>
  )
}

// The thread page: the post, its links, the moderation bar, the comment tree,
// and the reply box (req-forum AC-6.2, AC-6.3, AC-6.4).
export function ThreadDetail({
  threadId,
  subforums,
  rosters,
}: {
  threadId: string
  subforums: ForumSubforum[]
  rosters: Rosters
}) {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const detail = useInfiniteQuery({
    queryKey: forumKeys.thread(scope, threadId),
    queryFn: ({ pageParam, signal }) =>
      scoped(queryClient, scope, () => fetchForumThread(scope.workspace, threadId, pageParam, signal)),
    initialPageParam: 0,
    getNextPageParam: (_last, pages) =>
      pagingProgress(pages.map((page) => ({ page: page.page, offset: page.offset, rows: page.comments }))).next,
    retry: false,
  })
  const first = detail.data?.pages[0]
  const commentPaging = pagingProgress(
    (detail.data?.pages ?? []).map((page) => ({ page: page.page, offset: page.offset, rows: page.comments })),
  )
  const comments = mergeById((detail.data?.pages ?? []).map((page) => page.comments))
  const markRead = useMarkRead(threadId, detail.isSuccess && first !== undefined && access.view)
  const [replyTo, setReplyTo] = useState<string | undefined>(undefined)
  // Every draft and its send lock live here, above the reply and comment
  // boxes that mount and unmount, so moving the reply box never drops a lock
  // or lets a late answer touch another draft.
  const drafts = useDrafts(threadMemoryKey(scope, threadId, 'drafts'))
  const [receipt, setReceipt] = useState('')
  const subscription = useSubscription(threadId, first?.subscription_state, first?.requestSeq ?? 0)

  if (detail.isPending) {
    return (
      <div className="space-y-3 p-4" aria-busy="true">
        <Skeleton className="h-6 w-2/3" />
        <Skeleton className="h-24 w-full" />
      </div>
    )
  }
  if (!first) {
    const refusal = forumRefusal(detail.error)
    const missing = refusal.code === 'not_found'
    return (
      <ErrorState
        title={missing ? 'This thread is not available' : 'Conveyor could not read this thread'}
        error={new Error(refusal.message)}
        onRetry={missing ? undefined : () => void detail.refetch()}
        retrying={detail.isFetching}
      />
    )
  }
  const thread = first.thread
  const archived = thread.state === 'archived'
  const subforum = subforums.find((item) => item.id === thread.subforum_id)
  const refreshAfterPost = () => {
    if (!isCurrentForumScope(queryClient, scope)) return
    void queryClient.invalidateQueries({ queryKey: forumKeys.thread(scope, threadId) })
    void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(scope), 'threads'] })
    subscription.reconcile()
  }
  // The recovery read after a lost comment answer: the thread and the list.
  const readAgain = () =>
    isCurrentForumScope(queryClient, scope)
      ? readAgainAfterLostAnswer(queryClient, [forumKeys.thread(scope, threadId), [...forumScopeKey(scope), 'threads']])
      : Promise.resolve({ ok: false })
  const postReply = (parentId?: string) =>
    drafts.send(
      draftKey(parentId),
      async (body) => {
        try {
          await postForumComment(scope.workspace, threadId, {
            body,
            ...(parentId ? { parent_comment_id: parentId } : {}),
          })
        } catch (error) {
          // Thread detail state: "pending | refusal | Show reason at source.
          // Keep draft and branch. Refetch on conflict." A conflict such as
          // thread_archived reads the thread again; the draft stays in its slot.
          // A lost answer can hide a stored comment, so the thread is read
          // again before any new send (write then fail: refresh before an
          // explicit new send after uncertainty); useDrafts holds the draft
          // through that read (readAgain below).
          const conflict = error instanceof ForumRequestError && error.status === 409
          if (conflict && isCurrentForumScope(queryClient, scope)) {
            void queryClient.invalidateQueries({ queryKey: forumKeys.thread(scope, threadId) })
            void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(scope), 'threads'] })
          }
          throw error
        }
        if (!isCurrentForumScope(queryClient, scope)) return
        setReceipt(
          detail.hasNextPage ? 'Your comment is posted. It shows when its page loads.' : 'Your comment is posted.',
        )
        // A reply box still on the branch this reply answered closes.
        if (parentId) setReplyTo((current) => (current === parentId ? undefined : current))
        refreshAfterPost()
      },
      readAgain,
    )
  const composerProps = (parentId?: string) => {
    const key = draftKey(parentId)
    const slot = drafts.slot(key)
    return {
      maxBytes: forumBounds.commentBodyBytes,
      rosters,
      value: slot.text,
      busy: slot.pending,
      refusal: slot.refusal,
      onRefresh: slot.recovery === 'failed' ? () => void drafts.recover(key, readAgain) : undefined,
      readRefusal: slot.recovery === 'failed' ? slot.readRefusal : undefined,
      onChange: (text: string) => drafts.edit(key, text),
      onSubmit: () => void postReply(parentId),
    }
  }
  return (
    <article className="min-w-0 space-y-4 p-4 lg:p-6" aria-labelledby="forum-thread-title">
      <header className="min-w-0 space-y-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs text-faint">
          <span className="[overflow-wrap:anywhere]">{subforum?.name ?? 'Archived sub-forum'}</span>
          <Badge variant={thread.state === 'open' ? 'positive' : 'outline'}>{stateLabels[thread.state]}</Badge>
          {thread.humans_only && <Badge variant="outline">People only</Badge>}
          <RelativeTime value={thread.created_at} />
        </div>
        <h2 id="forum-thread-title" className="text-lg font-semibold tracking-tight [overflow-wrap:anywhere]">
          {thread.title}
        </h2>
        <AuthorBadge author={thread.author} />
      </header>
      <PostBody
        body={thread.body ?? ''}
        mentionedUsers={thread.mentioned_users}
        mentionedHandles={thread.mentioned_handles}
      />
      <div className="flex flex-wrap items-center gap-2">
        <SubscriptionToggle subscription={subscription} />
        {markRead.problem && access.view && (
          <span role="alert" className="inline-flex flex-wrap items-center gap-2 text-xs text-muted">
            {markRead.problem}
            <Button variant="ghost" size="sm" onClick={markRead.retry}>
              Mark as read
            </Button>
          </span>
        )}
      </div>
      <ThreadLinks threadId={threadId} links={first.links} requestSeq={first.requestSeq} archived={archived} />
      {access.moderate && <ModerationBar thread={thread} links={first.links} />}
      <section aria-label="Comments" className="min-w-0 space-y-3 border-t border-border pt-4">
        <h3 className="text-sm font-semibold">
          {thread.comment_count} {thread.comment_count === 1 ? 'comment' : 'comments'}
        </h3>
        {detail.isError && (
          <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-muted">
            This thread may be out of date. {forumRefusal(detail.error).message}
            <Button variant="ghost" size="sm" onClick={() => void detail.refetch()}>
              Refresh
            </Button>
          </div>
        )}
        <CommentTree
          comments={comments}
          canReply={access.participate && !archived}
          replyTo={replyTo}
          onReply={(id) => {
            setReceipt('')
            // A branch opens with an empty draft, unless its own reply is
            // still being sent: then it shows that frozen text.
            if (id !== replyTo) drafts.open(draftKey(id))
            setReplyTo(id)
          }}
          onCancelReply={() => {
            if (replyTo) drafts.discard(draftKey(replyTo))
            setReplyTo(undefined)
          }}
          renderReplyComposer={(parentId, blocked) => (
            <Composer
              {...composerProps(parentId)}
              label="Reply"
              submitLabel="Post reply"
              autoFocus
              blocked={blocked ? 'This reply has no comment to answer.' : undefined}
              onCancel={() => {
                drafts.discard(draftKey(parentId))
                setReplyTo(undefined)
              }}
            />
          )}
        />
        {detail.hasNextPage && (
          <Button
            variant="secondary"
            size="sm"
            // Never while any read of the thread is out, so a next page never
            // cancels a refresh of the pages already shown.
            disabled={detail.isFetching}
            onClick={() => void detail.fetchNextPage({ cancelRefetch: false })}
          >
            {detail.isFetchingNextPage ? 'Loading…' : 'Show more comments'}
          </Button>
        )}
        {commentPaging.incomplete && (
          <Button variant="secondary" size="sm" disabled={detail.isFetching} onClick={() => void detail.refetch()}>
            Refresh
          </Button>
        )}
        {receipt && (
          <p role="status" className="text-xs text-muted">
            {receipt}
          </p>
        )}
        {access.participate &&
          (archived ? (
            <p className="text-sm text-muted">This thread is archived. Reopen it to add comments.</p>
          ) : (
            !replyTo && <Composer {...composerProps()} label="Add a comment" submitLabel="Post comment" />
          ))}
      </section>
    </article>
  )
}

// Marks the thread read once per visible open, after its read succeeds
// (component-forum invariant 14). A notice or a refetch sends no second mark.
function useMarkRead(threadId: string, visible: boolean) {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const sent = useRef(false)
  const [problem, setProblem] = useState('')
  const send = useRef(async () => {})
  send.current = async () => {
    if (!access.view) return
    setProblem('')
    try {
      await markForumThreadRead(scope.workspace, threadId)
      if (!isCurrentForumScope(queryClient, scope)) return
      void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(scope), 'threads'] })
      void queryClient.invalidateQueries({ queryKey: forumKeys.thread(scope, threadId) })
    } catch (error) {
      if (!isCurrentForumScope(queryClient, scope)) return
      setProblem(`Conveyor could not mark this thread as read. ${forumRefusal(error, { write: true }).message}`)
    }
  }
  useEffect(() => {
    if (!visible || sent.current) return
    sent.current = true
    void send.current()
  }, [visible])
  return { problem, retry: () => void send.current() }
}

// Drafts of the thread view (plan "Composer state"). Each draft has its own
// slot: the root comment, and one per reply parent. A slot holds its text,
// whether its send is in flight, and the last refusal. A send freezes its
// slot, so the text cannot change while the request is out and a second send
// is refused at once; the answer then settles only that slot. Success clears
// the slot's frozen text, and a refusal unfreezes it with the text unchanged.
// The slots live above the boxes, so a box that unmounts and mounts again
// shows the same text and lock.
// After a lost answer the slot stays pending while the page reads again
// ('reading'), and keeps its text locked with Refresh while that read has
// failed ('failed'), until a read succeeds (plan "Write then fail": refresh
// before an explicit new send after uncertainty).
type DraftSlot = {
  text: string
  pending: boolean
  refusal?: ForumRefusal
  recovery?: 'reading' | 'failed'
  // The refusal of the recovery read that failed, shown with Refresh.
  readRefusal?: ForumRefusal
}
type ReadAgain = () => Promise<{ ok: boolean; refusal?: ForumRefusal }>

const emptySlot: DraftSlot = { text: '', pending: false }

function draftKey(parentId?: string) {
  return parentId ? `reply:${parentId}` : 'root'
}

// The drafts of one caller, workspace and thread. They outlive the view only
// while locked: a send still out or a lost answer not yet read again keeps
// its slot when the person opens another thread and returns, so the return
// does not unlock a new send before a read of the thread succeeds (Write then
// fail: refresh before an explicit new send after uncertainty). Every other
// draft resets on a thread change (Thread detail state).
const draftMemory = pageMemory<Record<string, DraftSlot>>()
const noSlots: Record<string, DraftSlot> = {}

function lockedSlots(slots: Record<string, DraftSlot>) {
  const kept = Object.entries(slots).filter(([, slot]) => slot.pending || slot.recovery !== undefined)
  return kept.length > 0 ? Object.fromEntries(kept) : undefined
}

function useDrafts(memoryKey: string) {
  const slots = useSyncExternalStore(draftMemory.subscribe, () => draftMemory.get(memoryKey)) ?? noSlots
  useEffect(
    () => () => {
      const current = draftMemory.get(memoryKey)
      if (current) draftMemory.set(memoryKey, lockedSlots(current))
    },
    [memoryKey],
  )
  // Read and written at once, so a second click before the next render sees
  // the lock, and a late answer reaches the slot after the view has gone.
  const update = (key: string, change: (slot: DraftSlot) => DraftSlot) => {
    const current = draftMemory.get(memoryKey) ?? noSlots
    draftMemory.set(memoryKey, { ...current, [key]: change(current[key] ?? emptySlot) })
  }
  const recover = async (key: string, readAgain: ReadAgain) => {
    update(key, (current) => ({ ...current, pending: true, recovery: 'reading', readRefusal: undefined }))
    const result = await readAgain()
    update(key, (current) => ({
      ...current,
      pending: false,
      recovery: result.ok ? undefined : 'failed',
      readRefusal: result.refusal,
    }))
  }
  return {
    slot: (key: string) => slots[key] ?? emptySlot,
    edit: (key: string, text: string) => update(key, (slot) => (slot.pending ? slot : { ...slot, text })),
    // Opening a branch starts an empty draft unless that branch is sending or
    // holds a refused send, whose text and reason stay until success or an
    // explicit discard (plan "Composer state": refusal returns to draft with
    // the message).
    open: (key: string) => update(key, (slot) => (slot.pending || slot.refusal ? slot : emptySlot)),
    // Cancel or Close reply: the explicit discard. A send in flight keeps its
    // slot until it settles.
    // A slot whose answer was lost stays until a read succeeds.
    discard: (key: string) => update(key, (slot) => (slot.pending || slot.recovery ? slot : emptySlot)),
    send: async (key: string, post: (text: string) => Promise<void>, readAgain: ReadAgain) => {
      const slot = (draftMemory.get(memoryKey) ?? noSlots)[key] ?? emptySlot
      if (slot.pending || slot.recovery) return
      update(key, (current) => ({ ...current, pending: true, refusal: undefined }))
      try {
        await post(slot.text)
        update(key, () => emptySlot)
      } catch (error) {
        const refusal = forumRefusal(error, { write: true })
        update(key, (current) => ({ ...current, pending: refusal.uncertain, refusal }))
        if (refusal.uncertain) await recover(key, readAgain)
      }
    },
    recover: (key: string, readAgain: ReadAgain) => recover(key, readAgain),
  }
}

type SubscriptionView = {
  state: ForumSubscriptionState | undefined
  pending: boolean
  // The refusal of the last change, with its message and every field.
  problem: ForumRefusal | undefined
  toggle: () => void
  reconcile: () => void
  // False while the caller's access is refused or being checked again.
  usable: boolean
  // The newest check failed, and its refusal. A later read or a change ends it.
  checkFailed: boolean
  checkRefusal: ForumRefusal | undefined
}

// Your own subscription on the thread (req-forum AC-6.4; component-operator-
// notifications v5). The control waits for a confirmed value, sends one PUT
// with the explicit opposite state, and reads the state again after an
// uncertain answer or after your own comment.
//
// Every read (a detail page or a subscription check) carries the sequence
// number taken when it was sent. The shown value comes from the newest read
// sent after the last change completed: no read counts while a PUT is out,
// and a read sent before the PUT completed never counts afterwards. When a
// PUT completes, detail reads still in flight are cancelled, the cached
// detail takes the confirmed value, and a fresh detail read follows.
// The subscription record of one caller, workspace and thread. It outlives
// the thread view, so a return to the thread keeps the sequence floor, the
// confirmed or unknown state, and a change still out: a detail page read
// before the last change never counts, even from the cache (plan
// "Subscription state": discard older reads across a PUT; disable until a
// confirmed value exists).
type SubscriptionRecord = {
  // The sequence number behind the shown value, or of the last change.
  seq: number
  state?: ForumSubscriptionState
  pending: boolean
  // The refusal of the last change, with its message and every field.
  problem?: ForumRefusal
  // The newest check, a check that waits for access, and the refusal of a
  // failed check with its sequence number.
  latestCheck: number
  checkDue: boolean
  check?: { seq: number; refusal: ForumRefusal }
}
const noSubscription: SubscriptionRecord = { seq: 0, pending: false, latestCheck: 0, checkDue: false }
const subscriptions = pageMemory<SubscriptionRecord>()

function subscriptionRecord(key: string) {
  return subscriptions.get(key) ?? noSubscription
}

function updateSubscription(key: string, change: Partial<SubscriptionRecord>) {
  subscriptions.set(key, { ...subscriptionRecord(key), ...change })
}

// A read counts only when it was sent after the shown value and no change is
// out. A read sent after a failed check also ends that failure.
function adoptSubscription(key: string, next: ForumSubscriptionState, readSeq: number) {
  const current = subscriptionRecord(key)
  if (current.pending || readSeq <= current.seq) return
  updateSubscription(key, {
    seq: readSeq,
    state: next,
    ...(current.check && readSeq > current.check.seq ? { check: undefined } : {}),
  })
}

function useSubscription(threadId: string, fromDetail: ForumSubscriptionState | undefined, detailSeq: number) {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const key = threadMemoryKey(scope, threadId, 'subscription')
  const record = useSyncExternalStore(subscriptions.subscribe, () => subscriptions.get(key)) ?? noSubscription
  useEffect(() => {
    if (fromDetail) adoptSubscription(key, fromDetail, detailSeq)
  }, [key, fromDetail, detailSeq])
  // Access at the latest render, read when a check is due: a check asked for
  // while access is paused waits until access returns.
  const viewRef = useRef(access.view)
  viewRef.current = access.view
  const reconcile = () => {
    if (!viewRef.current) {
      updateSubscription(key, { checkDue: true })
      return
    }
    const readSeq = nextForumSequence()
    updateSubscription(key, { checkDue: false, latestCheck: readSeq, check: undefined })
    fetchForumSubscription(scope.workspace, threadId).then(
      (next) => {
        if (isCurrentForumScope(queryClient, scope)) adoptSubscription(key, next, readSeq)
      },
      // A failed check shows the server's refusal beside the control, with
      // Check again, whether or not a value is shown (plan "Refusals in check
      // order", GET T/subscription); an access refusal also reaches the
      // page's access handler through the transport. A failure passes the
      // same test as an answer ("Discard older reads across a PUT"): it
      // reports nothing while a change is out, or when a change or a read
      // sent after this check has set the shown value, or when a newer check
      // was sent.
      (error) => {
        if (!isCurrentForumScope(queryClient, scope)) return
        const current = subscriptionRecord(key)
        if (readSeq !== current.latestCheck || current.pending || readSeq <= current.seq) return
        updateSubscription(key, { check: { seq: readSeq, refusal: forumRefusal(error) } })
      },
    )
  }
  const reconcileRef = useRef(reconcile)
  reconcileRef.current = reconcile
  useEffect(() => {
    if (access.view && subscriptionRecord(key).checkDue) reconcileRef.current()
  }, [key, access.view])
  // On entry, a state left unknown by a change whose answer was lost is read
  // again ("GET subscription for confirmation or recovery").
  useEffect(() => {
    const current = subscriptionRecord(key)
    if (current.seq > 0 && current.state === undefined && !current.pending && !current.checkDue) {
      reconcileRef.current()
    }
  }, [key])
  const detailLoaded = detailSeq > 0
  useEffect(() => {
    // A detail answer without a state is not a confirmed value: read it.
    if (detailLoaded && !fromDetail) reconcileRef.current()
  }, [detailLoaded, fromDetail])
  const toggle = () => {
    const current = subscriptionRecord(key)
    if (!current.state || current.pending || !access.view) return
    const target: ForumSubscriptionState = current.state === 'subscribed' ? 'unsubscribed' : 'subscribed'
    // A change supersedes the refusal of an earlier change or check.
    updateSubscription(key, { pending: true, problem: undefined, check: undefined })
    setForumSubscription(scope.workspace, threadId, target).then(
      async (next) => {
        // Taken at completion: every read sent before now is older.
        const completedSeq = nextForumSequence()
        if (!isCurrentForumScope(queryClient, scope)) {
          // The answer belongs to a scope no longer shown: it is ignored, and
          // the state is read again when the thread opens there.
          updateSubscription(key, { pending: false, seq: completedSeq, state: undefined })
          return
        }
        const threadKey = forumKeys.thread(scope, threadId)
        await queryClient.cancelQueries({ queryKey: threadKey, exact: true })
        queryClient.setQueryData<InfiniteData<ForumThreadDetailView>>(threadKey, (data) =>
          data
            ? {
                ...data,
                pages: data.pages.map((page, index) => (index === 0 ? { ...page, subscription_state: next } : page)),
              }
            : data,
        )
        updateSubscription(key, {
          pending: false,
          seq: Math.max(subscriptionRecord(key).seq, completedSeq),
          state: next,
          check: undefined,
        })
        void queryClient.invalidateQueries({ queryKey: threadKey, exact: true })
      },
      (error) => {
        if (!isCurrentForumScope(queryClient, scope)) {
          updateSubscription(key, { pending: false, seq: nextForumSequence(), state: undefined })
          return
        }
        const refusal = forumRefusal(error, { write: true, fallback: 'Choose Subscribe or Unsubscribe.' })
        // No answer: the stored state is unknown until a check confirms it
        // (plan "Subscription state": reconcile by GET after an uncertain
        // result; disable until a confirmed value exists). The change may
        // have happened, so every read sent before now is older than it
        // ("Discard older reads across a PUT"); only the check below, or a
        // later read, can confirm the state.
        if (refusal.uncertain) {
          updateSubscription(key, {
            pending: false,
            problem: refusal,
            seq: Math.max(subscriptionRecord(key).seq, nextForumSequence()),
            state: undefined,
          })
          reconcileRef.current()
        } else {
          updateSubscription(key, { pending: false, problem: refusal })
        }
      },
    )
  }
  return {
    state: record.state,
    pending: record.pending,
    problem: record.problem,
    toggle,
    reconcile: () => reconcileRef.current(),
    usable: access.view,
    checkFailed: record.check !== undefined,
    checkRefusal: record.check?.refusal,
  } satisfies SubscriptionView
}

function SubscriptionToggle({ subscription }: { subscription: SubscriptionView }) {
  const subscribed = subscription.state === 'subscribed'
  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      <Button
        variant="secondary"
        size="sm"
        aria-pressed={subscription.state === undefined ? undefined : subscribed}
        disabled={subscription.state === undefined || subscription.pending || !subscription.usable}
        onClick={subscription.toggle}
      >
        {subscribed ? <BellOff aria-hidden="true" /> : <Bell aria-hidden="true" />}
        {subscription.state === undefined ? 'Subscription' : subscribed ? 'Unsubscribe' : 'Subscribe'}
      </Button>
      {subscription.problem && (
        <span role="alert" className="text-xs text-failure [overflow-wrap:anywhere]">
          {subscription.problem.message}
          <RefusalFields refusal={subscription.problem} />
        </span>
      )}
      {subscription.checkFailed && subscription.usable && (
        <span role="alert" className="inline-flex flex-wrap items-center gap-2 text-xs text-muted">
          Conveyor could not read your subscription.
          {/* The server's own refusal of the check, when one arrived. */}
          {subscription.checkRefusal && subscription.checkRefusal.status !== 0 && (
            <span className="[overflow-wrap:anywhere]">
              {subscription.checkRefusal.message}
              <RefusalFields refusal={subscription.checkRefusal} />
            </span>
          )}
          <Button variant="ghost" size="sm" onClick={subscription.reconcile}>
            Check again
          </Button>
        </span>
      )}
    </span>
  )
}
