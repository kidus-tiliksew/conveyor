import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link2, Trash2 } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { createReplyLink, revokeReplyLink } from '../../lib/api'
import { crateQueryKey } from '../../lib/query-keys'
import type { CrateDetail, CrateReplyLink } from '../../lib/types'
import { absoluteTime, actorName, relativeTime } from '../../lib/utils'
import { useWorkspaceSelection, workspaceMembersQueryOptions } from '../app-shell'
import { Button } from '../ui/button'
import { CopyButton } from '../ui/copy-button'
import { Dialog } from '../ui/dialog'

// The panel's rule (component-reply-links invariant 15). The panel knows the
// latest link state from the newest of two sources: a successful crate read,
// counted by the read revision (the query's data update count), and the
// answer of the panel's own act, which holds until a read that started after
// it succeeds. "Asks first" means that Create opens the confirmation before it
// replaces a link.
//
// | Event \ state | No link known | A link known, its value shown | A link known, no value | Notice "replaced or revoked" |
// | --- | --- | --- | --- | --- |
// | Create answer (link L) | L known, value shown, asks first from now | L known, value of L shown, asks first | L known, value shown, asks first | notice cleared, L known, value shown, asks first |
// | Newer read names the same link | no change | value stays, asks first | no change, asks first | notice stays |
// | Newer read names another link M | M known, no value, asks first | M known, value dropped, notice "replaced", asks first | M known, asks first | notice stays, M known |
// | Newer read names none | no change, asks nothing | no link, value dropped, notice "revoked", asks nothing | no link, asks nothing | notice stays, no link |
// | Own revoke answer | no change | no link, value dropped, notice "revoked" | no link | notice stays, no link |
// | Capability lost | no controls | value dropped for good, no controls | no controls | notice stays, no controls |
// | Late create answer: capability lost, or the panel left its workspace or crate | not shown | not shown | not shown | not shown |
//
// A read is newer only when its revision is above the revision recorded when
// the act answered, after every read that started before the answer was
// cancelled. A failed read changes no revision, so it says nothing. A late
// create answer still proves a link: when the capability is lost, the panel
// records the link and drops the value; when the panel has left, it records
// nothing, and the next read shows the link.

// The link state an act proved, and the read revision at its answer.
type Proven = { link: CrateReplyLink | null; revision: number }
// The value of the link this panel created. It lives in this state only.
type Shown = { id: string; value: string }
type Notice = 'replaced' | 'revoked'

function actError(error: unknown, fallback: string) {
  // A rejected fetch has no answer: the act may or may not have happened, so
  // the panel reads the crate again and shows what the read says.
  if (error instanceof TypeError) return 'Conveyor did not answer. Check your connection and try again.'
  return error instanceof Error && error.message ? error.message : fallback
}

// The revision of successful crate reads: TanStack Query's data update count
// of the crate query. It changes on every successful read, also when the
// read returns the same data and the crate object stays the same.
function useReadRevision(queryKey: readonly unknown[]) {
  const queryClient = useQueryClient()
  const read = useCallback(() => queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0, [queryClient, queryKey])
  const subscribe = useCallback(
    (onChange: () => void) => queryClient.getQueryCache().subscribe(onChange),
    [queryClient],
  )
  return useSyncExternalStore(subscribe, read, read)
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
  const queryKey = useMemo(() => crateQueryKey(workspace, crate.id), [workspace, crate.id])
  const revision = useReadRevision(queryKey)
  const [proven, setProven] = useState<Proven | null>(null)
  const [shown, setShown] = useState<Shown | null>(null)
  const [notice, setNotice] = useState<Notice | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [confirming, setConfirming] = useState(false)
  // Set while an act is in flight, so a second click sends nothing.
  const acting = useRef(false)
  const mounted = useRef(true)
  // The live capability, read when an act answers.
  const allowed = useRef(canAct)
  allowed.current = canAct
  // The link of the newest successful read, from the same cache state as the
  // revision. The crate prop is the fallback before the first read lands.
  const cached = queryClient.getQueryData<CrateDetail>(queryKey)
  const readLink = cached ? cached.reply_link : crate.reply_link
  // The latest known link state: an act's answer until a newer read, and the
  // read otherwise.
  const current = proven && revision <= proven.revision ? proven : null
  const link = current ? current.link : readLink
  const open = crate.state === 'open'
  // Names the creator. The read runs only when there is a link to name.
  const members = useQuery({ ...workspaceMembersQueryOptions(workspace), enabled: Boolean(workspace && link) })

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  // Capability lost: the value is dropped for good.
  useEffect(() => {
    if (!canAct) setShown(null)
  }, [canAct])

  // A newer successful read decides the latest link state. When it names
  // another link, or none, the value this panel shows ends with a notice.
  // While an act's answer stands, no read overrules it.
  useEffect(() => {
    if (proven && revision <= proven.revision) return
    if (proven) setProven(null)
    if (shown && readLink?.id !== shown.id) {
      setShown(null)
      setNotice(readLink ? 'replaced' : 'revoked')
    }
  }, [proven, revision, shown, readLink])

  // Records what an act's answer proves. Reads that started before the
  // answer are cancelled, so only a newer read can overrule it. The caller
  // then starts that newer read.
  const prove = async (proved: CrateReplyLink | null) => {
    await queryClient.cancelQueries({ queryKey })
    const at = queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0
    if (!mounted.current) return false
    setProven({ link: proved, revision: at })
    return true
  }

  const create = async () => {
    setConfirming(false)
    if (acting.current) return
    acting.current = true
    setBusy(true)
    setError('')
    try {
      const issued = await createReplyLink(workspace, crate.id)
      // A panel that left its workspace or crate records nothing.
      if (!mounted.current) return
      const { value, ...metadata } = issued
      if (!(await prove(metadata))) return
      // A user who lost the capability while the act ran gets no value.
      if (allowed.current) {
        setShown({ id: issued.id, value })
        setNotice(null)
      }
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
      if (!(await prove(null))) return
      if (shown) {
        setShown(null)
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

  const address = shown ? `${window.location.origin}/reply#${shown.value}` : ''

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
        {shown && (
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
