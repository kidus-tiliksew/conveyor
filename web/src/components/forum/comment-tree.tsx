import { ChevronDown, ChevronRight, CornerUpLeft, Reply } from 'lucide-react'
import { type ReactNode, useMemo, useState } from 'react'
import { commentTree, maxCommentDepth } from '../../lib/forum'
import type { ForumComment } from '../../lib/types'
import { useMediaQuery, wideLayoutQuery } from '../../lib/use-media-query'
import { Button } from '../ui/button'
import { AuthorBadge, PostBody, RelativeTime } from './thread-detail'

// The visual indent stops at a few steps so a deep branch stays readable on
// a phone; the logical depth shows as a level label beyond that.
const indentSteps = { narrow: { steps: 3, px: 12 }, wide: { steps: 8, px: 16 } }

// The nested comment tree with one Reply per branch (req-forum AC-6.2). Rows
// are keyed by comment ID, so a refetch updates them in place and an open
// reply box keeps its text.
export function CommentTree({
  comments,
  canReply,
  replyTo,
  onReply,
  onCancelReply,
  renderReplyComposer,
}: {
  comments: ForumComment[]
  canReply: boolean
  replyTo?: string
  onReply: (commentId: string) => void
  onCancelReply: () => void
  renderReplyComposer: (parentId: string, blocked: boolean) => ReactNode
}) {
  const wide = useMediaQuery(wideLayoutQuery)
  const indent = wide ? indentSteps.wide : indentSteps.narrow
  const rows = useMemo(() => commentTree(comments), [comments])
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set())
  const parentMissing = replyTo !== undefined && !comments.some((comment) => comment.id === replyTo)
  if (rows.length === 0) {
    return <p className="text-sm text-muted">No comments yet.</p>
  }
  const visible: typeof rows = []
  let hideBelow: number | undefined
  for (const row of rows) {
    if (hideBelow !== undefined && row.depth > hideBelow) continue
    hideBelow = collapsed.has(row.comment.id) ? row.depth : undefined
    visible.push(row)
  }
  const toggle = (id: string) =>
    setCollapsed((current) => {
      const next = new Set(current)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  return (
    <>
      {canReply && parentMissing && (
        <div className="space-y-2">
          <div role="alert" className="flex flex-wrap items-center gap-2 text-sm text-muted">
            The comment you reply to is no longer shown, so your reply cannot be posted. Copy your text if you want to
            keep it.
            <Button variant="ghost" size="sm" onClick={onCancelReply}>
              Close reply
            </Button>
          </div>
          {renderReplyComposer(replyTo, true)}
        </div>
      )}
      <ol aria-label="Comment tree" className="min-w-0 space-y-2">
        {visible.map(({ comment, depth, orphan, childCount }) => {
          const steps = Math.min(depth - 1, indent.steps)
          const deep = depth - 1 > indent.steps
          const isCollapsed = collapsed.has(comment.id)
          const atLimit = depth >= maxCommentDepth
          return (
            <li
              key={comment.id}
              id={`comment-${comment.id}`}
              data-depth={depth}
              style={{ marginLeft: steps * indent.px }}
              className="min-w-0"
            >
              {orphan && (
                <p className="mb-1 border-l-2 border-dashed border-border pl-2 text-xs text-faint">
                  Reply to a comment that is not loaded yet.
                </p>
              )}
              <div
                className={`min-w-0 rounded-md border-l-2 pl-3 ${depth > 1 ? 'border-border' : 'border-transparent'}`}
              >
                <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
                  <AuthorBadge author={comment.author} />
                  <span className="text-xs text-faint">
                    <RelativeTime value={comment.created_at} />
                  </span>
                  {deep && <span className="text-xs text-faint">Level {depth}</span>}
                  {deep && comment.parent_comment_id && (
                    <a
                      href={`#comment-${comment.parent_comment_id}`}
                      className="inline-flex items-center gap-0.5 text-xs text-muted hover:text-foreground"
                    >
                      <CornerUpLeft className="size-3" aria-hidden="true" />
                      Go to parent
                    </a>
                  )}
                </div>
                <div className="mt-1 min-w-0 max-w-full">
                  <PostBody
                    body={comment.body}
                    mentionedUsers={comment.mentioned_users}
                    mentionedHandles={comment.mentioned_handles}
                  />
                </div>
                <div className="mt-1 flex flex-wrap items-center gap-1">
                  {canReply &&
                    (atLimit ? (
                      <span className="text-xs text-faint">
                        Replies stop at {maxCommentDepth} levels. Reply to an earlier comment.
                      </span>
                    ) : (
                      <Button variant="ghost" size="sm" onClick={() => onReply(comment.id)}>
                        <Reply aria-hidden="true" />
                        Reply
                      </Button>
                    ))}
                  {childCount > 0 && (
                    <Button variant="ghost" size="sm" aria-expanded={!isCollapsed} onClick={() => toggle(comment.id)}>
                      {isCollapsed ? <ChevronRight aria-hidden="true" /> : <ChevronDown aria-hidden="true" />}
                      {isCollapsed ? `Show replies (${childCount})` : 'Hide replies'}
                    </Button>
                  )}
                </div>
                {canReply && replyTo === comment.id && (
                  <div className="mt-2">{renderReplyComposer(comment.id, false)}</div>
                )}
              </div>
            </li>
          )
        })}
      </ol>
    </>
  )
}
