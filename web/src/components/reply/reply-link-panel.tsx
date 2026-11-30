import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link2, Trash2 } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { createReplyLink, revokeReplyLink } from '../../lib/api'
import { crateQueryKey } from '../../lib/query-keys'
import type { CrateDetail } from '../../lib/types'
import { absoluteTime, actorName, relativeTime } from '../../lib/utils'
import { useWorkspaceSelection, workspaceMembersQueryOptions } from '../app-shell'
import { Button } from '../ui/button'
import { CopyButton } from '../ui/copy-button'
import { Dialog } from '../ui/dialog'

// The link this panel created, held in the mounted panel only. `base` is the
// crate read's update count once the create answered and every older read
// was cancelled, so only a read that started after the create can say that
// the link was replaced or revoked.
type Fresh = { id: string; value: string; base: number }
type Notice = 'replaced' | 'revoked'

function actError(error: unknown, fallback: string) {
  // A rejected fetch has no answer: the act may or may not have happened, so
  // the panel reads the crate again and shows what the read says.
  if (error instanceof TypeError) return 'Conveyor did not answer. Check your connection and try again.'
  return error instanceof Error && error.message ? error.message : fallback
}

/**
 * The reply-link panel of the crate page (component-reply-links invariant 15;
 * req-production-feedback AC-9.1, AC-9.6; req-security-boundaries AC-2.8).
 * Every viewer sees whether the crate has a reply link, and who created it
 * and when. A user who may create tasks can create a link on an open crate
 * and revoke one. The link's value from the create answer stays in this
 * panel's state: it enters no Query cache entry, Mutation result, browser
 * storage, or log line, and it is gone when the panel leaves.
 */
export function ReplyLinkPanel({ crate, canAct }: { crate: CrateDetail; canAct: boolean }) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const link = crate.reply_link
  const open = crate.state === 'open'
  // Names the creator. The read runs only when there is a link to name.
  const members = useQuery({ ...workspaceMembersQueryOptions(workspace), enabled: Boolean(workspace && link) })
  const [fresh, setFresh] = useState<Fresh | null>(null)
  const [notice, setNotice] = useState<Notice | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [confirming, setConfirming] = useState(false)
  // Set while an act is in flight, so a second click sends nothing.
  const acting = useRef(false)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  // A user who loses the right to create tasks loses the link it shows.
  useEffect(() => {
    if (!canAct) setFresh(null)
  }, [canAct])

  // A later crate read that names another link, or none, ends the link this
  // panel shows. A failed read changes no data, so it says nothing.
  useEffect(() => {
    if (!fresh) return
    const updates = queryClient.getQueryState(crateQueryKey(workspace, crate.id))?.dataUpdateCount ?? 0
    if (updates <= fresh.base || crate.reply_link?.id === fresh.id) return
    setFresh(null)
    setNotice(crate.reply_link ? 'replaced' : 'revoked')
  }, [crate, fresh, queryClient, workspace])

  const queryKey = crateQueryKey(workspace, crate.id)

  const create = async () => {
    setConfirming(false)
    if (acting.current) return
    acting.current = true
    setBusy(true)
    setError('')
    try {
      const issued = await createReplyLink(workspace, crate.id)
      if (!mounted.current) return
      // Reads that started before the create can name the earlier link.
      await queryClient.cancelQueries({ queryKey })
      const base = queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0
      if (!mounted.current) return
      setFresh({ id: issued.id, value: issued.value, base })
      setNotice(null)
      void queryClient.invalidateQueries({ queryKey })
    } catch (failure) {
      if (mounted.current) setError(actError(failure, 'Conveyor did not create the link.'))
      void queryClient.invalidateQueries({ queryKey })
    } finally {
      acting.current = false
      if (mounted.current) setBusy(false)
    }
  }

  const revoke = async () => {
    if (acting.current) return
    acting.current = true
    setBusy(true)
    setError('')
    try {
      await revokeReplyLink(workspace, crate.id)
      if (!mounted.current) return
      if (fresh) {
        setFresh(null)
        setNotice('revoked')
      }
      void queryClient.invalidateQueries({ queryKey })
    } catch (failure) {
      if (mounted.current) setError(actError(failure, 'Conveyor did not revoke the link.'))
      void queryClient.invalidateQueries({ queryKey })
    } finally {
      acting.current = false
      if (mounted.current) setBusy(false)
    }
  }

  const address = fresh ? `${window.location.origin}/reply#${fresh.value}` : ''

  return (
    <section aria-label="Reply link" className="min-w-0 rounded-lg border border-border bg-card" data-reply-link-panel>
      <header className="flex min-h-11 items-center border-b border-border px-4 py-2">
        <h2 className="flex items-center gap-1.5 text-sm font-medium">
          <Link2 aria-hidden className="size-3.5 text-muted" />
          Reply link
        </h2>
      </header>
      <div className="space-y-3 px-4 py-3 text-sm">
        {link ? (
          <p data-reply-link-state="active">
            This crate has a reply link. {actorName(link.created_by, members.data)} created it{' '}
            <time dateTime={link.created_at} title={absoluteTime(link.created_at)}>
              {relativeTime(link.created_at)}
            </time>
            .
          </p>
        ) : (
          <p data-reply-link-state="none">This crate has no reply link.</p>
        )}
        <p className="text-xs leading-5 text-muted">
          People outside the workspace can use a reply link to send a message to this crate. They need no account.
        </p>
        {fresh && (
          <div className="rounded-md border border-primary/30 bg-primary-soft p-3" data-reply-link-fresh>
            <p className="text-xs font-medium">New reply link</p>
            <p className="mt-1 break-all font-mono text-xs" data-reply-link-address>
              {address}
            </p>
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <CopyButton value={address} label="Copy link" showLabel />
            </div>
            <p className="mt-2 text-xs leading-5 text-muted">Copy this link now. Conveyor will not show it again.</p>
          </div>
        )}
        {notice && (
          <p role="status" className="rounded-md bg-attention-soft px-3 py-2 text-xs leading-5" data-reply-link-notice>
            {notice === 'replaced'
              ? 'The link shown before was replaced by a newer link. It no longer works.'
              : 'The link shown before was revoked. It no longer works.'}
          </p>
        )}
        {error && (
          <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-xs leading-5 text-failure">
            {error}
          </p>
        )}
        {canAct && (open || link) && (
          <div className="flex flex-wrap gap-2">
            {open && (
              <Button size="sm" disabled={busy} onClick={() => (link ? setConfirming(true) : void create())}>
                <Link2 aria-hidden />
                {link ? 'Create a new link' : 'Create a reply link'}
              </Button>
            )}
            {link && (
              <Button size="sm" variant="destructive" disabled={busy} onClick={() => void revoke()}>
                <Trash2 aria-hidden />
                Revoke link
              </Button>
            )}
          </div>
        )}
        {canAct && !open && !link && (
          <p className="text-xs leading-5 text-muted">Reopen the crate to create a reply link.</p>
        )}
      </div>
      {confirming && (
        <Dialog label="Replace the reply link" onClose={() => setConfirming(false)} className="max-w-md">
          <div className="p-5">
            <h2 className="text-base font-semibold">Replace the reply link?</h2>
            <p className="mt-2 text-sm leading-6 text-muted">
              The current link stops working when you create a new one. People who have the current link can no longer
              send messages through it.
            </p>
            <div className="mt-5 flex flex-wrap justify-end gap-2">
              <Button variant="outline" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
              <Button onClick={() => void create()}>Create a new link</Button>
            </div>
          </div>
        </Dialog>
      )}
    </section>
  )
}
