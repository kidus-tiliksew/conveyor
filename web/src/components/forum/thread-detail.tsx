import { type InfiniteData, useInfiniteQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Bell, BellOff, Bot, User } from 'lucide-react'
import { type ReactNode, useEffect, useRef, useState } from 'react'
import {
  authorView,
  bodyParts,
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
  nextPageOffset,
  postForumComment,
  scoped,
  setForumSubscription,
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
import { cn } from '../../lib/utils'
import { useForumAccess } from '../../pages/forum'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { CopyButton } from '../ui/copy-button'
import { ErrorState } from '../ui/error-state'
import { Skeleton } from '../ui/skeleton'
import { CommentTree } from './comment-tree'
import { Composer } from './composer'
import { LinkRemoveButton, ModerationBar } from './moderation'

export const stateLabels: Record<ForumThreadState, string> = {
  open: 'Open',
  resolved: 'Resolved',
  archived: 'Archived',
}

type ForumThreadDetailView = Awaited<ReturnType<typeof fetchForumThread>>

export type Rosters = { members: ForumMember[]; agents: ForumAgent[] }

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

// A post body as escaped text with the mentions the server resolved. React
// escapes every string, and nothing here renders Markdown or HTML.
export function PostBody({
  body,
  mentionedUsers,
  mentionedHandles,
}: {
  body: string
  mentionedUsers: ForumMention[]
  mentionedHandles: string[]
}) {
  const parts = bodyParts(body, mentionedUsers ?? [], mentionedHandles ?? [])
  return (
    <p className="whitespace-pre-wrap text-sm leading-6 [overflow-wrap:anywhere]">
      {parts.map((part, index) =>
        part.kind === 'text' ? (
          <span key={index}>{part.text}</span>
        ) : (
          <span
            key={index}
            data-mention={part.kind}
            title={part.kind === 'person' ? part.token : `Agent @${part.token}`}
            className={cn(
              'rounded px-0.5 font-medium',
              part.kind === 'person' ? 'bg-raised text-foreground' : 'bg-primary-soft text-primary',
            )}
          >
            @{part.kind === 'person' ? part.name : part.token}
          </span>
        ),
      )}
    </p>
  )
}

// One link of a thread. A task, document, or decision opens its page in the
// same workspace. A report or a file shows its type and its exact reference
// to copy, with no destination (plan approval answer 3).
export function LinkRow({ link, action }: { link: ForumLink; action?: ReactNode }) {
  const { scope } = useForumAccess()
  const destination = linkDestination(link)
  const label = linkKindLabels[link.target_kind] ?? link.target_kind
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
      {link.relation !== 'related' && (
        <span className="text-xs text-faint">{linkRelationLabels[link.relation] ?? link.relation}</span>
      )}
      {action}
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
    getNextPageParam: (last) => nextPageOffset(last.page, last.comments.length),
    retry: false,
  })
  const first = detail.data?.pages[0]
  const comments = mergeById((detail.data?.pages ?? []).map((page) => page.comments))
  const markRead = useMarkRead(threadId, detail.isSuccess && first !== undefined && access.view)
  const [replyTo, setReplyTo] = useState<string | undefined>(undefined)
  // The branch the reply box is on now, read when a send settles: a late
  // success for one branch never clears a draft typed for another.
  const replyToRef = useRef(replyTo)
  replyToRef.current = replyTo
  // Drafts live here, so a refetch or a moved reply box keeps the text.
  const [replyDraft, setReplyDraft] = useState('')
  const [rootDraft, setRootDraft] = useState('')
  const [receipt, setReceipt] = useState('')
  const subscription = useSubscription(threadId, first?.subscription_state, first?.requestedAt ?? 0)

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
  const postReply = async (body: string, parentId?: string) => {
    const comment = await postForumComment(scope.workspace, threadId, {
      body,
      ...(parentId ? { parent_comment_id: parentId } : {}),
    })
    if (!isCurrentForumScope(queryClient, scope)) return
    setReceipt(detail.hasNextPage ? 'Your comment is posted. It shows when its page loads.' : 'Your comment is posted.')
    refreshAfterPost()
    return comment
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
      {(first.links.length > 0 || access.moderate) && (
        <section aria-label="Links" className="min-w-0">
          <h3 className="text-xs font-medium uppercase tracking-wide text-faint">Links</h3>
          {first.links.length === 0 ? (
            <p className="py-1 text-sm text-muted">No links yet.</p>
          ) : (
            <ul className="divide-y divide-border">
              {first.links.map((link) => (
                <LinkRow
                  key={link.id}
                  link={link}
                  action={
                    access.moderate && !archived ? <LinkRemoveButton threadId={threadId} link={link} /> : undefined
                  }
                />
              ))}
            </ul>
          )}
        </section>
      )}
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
            if (id !== replyTo) setReplyDraft('')
            setReplyTo(id)
          }}
          onCancelReply={() => setReplyTo(undefined)}
          renderReplyComposer={(parentId, blocked) => (
            <Composer
              label="Reply"
              maxBytes={forumBounds.commentBodyBytes}
              rosters={rosters}
              submitLabel="Post reply"
              autoFocus
              value={replyDraft}
              onChange={setReplyDraft}
              blocked={blocked ? 'This reply has no comment to answer.' : undefined}
              onCancel={() => setReplyTo(undefined)}
              onSubmit={async (body) => {
                await postReply(body, parentId)
                // Clear only the draft of the branch this reply answered.
                if (replyToRef.current !== parentId) return
                setReplyTo(undefined)
                setReplyDraft('')
              }}
            />
          )}
        />
        {detail.hasNextPage && (
          <Button
            variant="secondary"
            size="sm"
            disabled={detail.isFetchingNextPage}
            onClick={() => void detail.fetchNextPage()}
          >
            {detail.isFetchingNextPage ? 'Loading…' : 'Show more comments'}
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
            !replyTo && (
              <Composer
                label="Add a comment"
                maxBytes={forumBounds.commentBodyBytes}
                rosters={rosters}
                submitLabel="Post comment"
                value={rootDraft}
                onChange={setRootDraft}
                onSubmit={async (body) => {
                  await postReply(body)
                  setRootDraft('')
                }}
              />
            )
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
      // An access refusal hides the act and reads identity again.
      access.refused(error)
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

type SubscriptionView = {
  state: ForumSubscriptionState | undefined
  pending: boolean
  problem: string
  toggle: () => void
  reconcile: () => void
  // False while the caller's access is refused or being checked again.
  usable: boolean
}

// Your own subscription on the thread (req-forum AC-6.4; component-operator-
// notifications v5). The control waits for a confirmed value, sends one PUT
// with the explicit opposite state, and reads the state again after an
// uncertain answer or after your own comment. Each shown value remembers when
// the request that produced it was sent; a detail read or a check that was
// sent earlier never replaces it, so loading more comments or a late detail
// answer cannot undo a confirmed change. A confirmed PUT also updates the
// cached detail.
function useSubscription(threadId: string, fromDetail: ForumSubscriptionState | undefined, requestedAt: number) {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const [state, setState] = useState<ForumSubscriptionState | undefined>(undefined)
  const [pending, setPending] = useState(false)
  const [problem, setProblem] = useState('')
  // When the request behind the shown value was sent.
  const confirmedAt = useRef(-1)
  const inFlight = useRef(false)
  const adopt = (next: ForumSubscriptionState, sentAt: number) => {
    if (inFlight.current || sentAt <= confirmedAt.current) return
    confirmedAt.current = sentAt
    setState(next)
  }
  const adoptRef = useRef(adopt)
  adoptRef.current = adopt
  useEffect(() => {
    if (fromDetail) adoptRef.current(fromDetail, requestedAt)
  }, [fromDetail, requestedAt])
  const reconcile = () => {
    if (!access.view) return
    const sentAt = Date.now()
    void fetchForumSubscription(scope.workspace, threadId).then(
      (next) => {
        if (isCurrentForumScope(queryClient, scope)) adoptRef.current(next, sentAt)
      },
      (error) => {
        if (isCurrentForumScope(queryClient, scope)) access.refused(error)
      },
    )
  }
  const reconcileRef = useRef(reconcile)
  reconcileRef.current = reconcile
  const detailLoaded = requestedAt > 0
  useEffect(() => {
    // A detail answer without a state is not a confirmed value: read it.
    if (detailLoaded && !fromDetail) reconcileRef.current()
  }, [detailLoaded, fromDetail])
  const toggle = () => {
    if (!state || inFlight.current || !access.view) return
    const target: ForumSubscriptionState = state === 'subscribed' ? 'unsubscribed' : 'subscribed'
    const sentAt = Date.now()
    inFlight.current = true
    setPending(true)
    setProblem('')
    setForumSubscription(scope.workspace, threadId, target).then(
      (next) => {
        inFlight.current = false
        if (!isCurrentForumScope(queryClient, scope)) return
        confirmedAt.current = Math.max(confirmedAt.current, sentAt)
        setState(next)
        setPending(false)
        queryClient.setQueryData<InfiniteData<ForumThreadDetailView>>(forumKeys.thread(scope, threadId), (data) =>
          data
            ? {
                ...data,
                pages: data.pages.map((page, index) => (index === 0 ? { ...page, subscription_state: next } : page)),
              }
            : data,
        )
      },
      (error) => {
        inFlight.current = false
        if (!isCurrentForumScope(queryClient, scope)) return
        access.refused(error)
        const refusal = forumRefusal(error, { write: true, fallback: 'Choose Subscribe or Unsubscribe.' })
        setProblem(refusal.message)
        setPending(false)
        if (refusal.uncertain) reconcile()
      },
    )
  }
  return { state, pending, problem, toggle, reconcile, usable: access.view } satisfies SubscriptionView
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
        <span role="alert" className="text-xs text-failure">
          {subscription.problem}
        </span>
      )}
    </span>
  )
}
