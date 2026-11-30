import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Copy, Link2, Trash2 } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { createReplyLink, revokeReplyLink } from '../../lib/api'
import { crateQueryKey } from '../../lib/query-keys'
import type { CallerIdentity, CrateDetail, CrateReplyLink } from '../../lib/types'
import { absoluteTime, actorName, relativeTime } from '../../lib/utils'
import { callerIdentityQueryOptions, useWorkspaceSelection, workspaceMembersQueryOptions } from '../app-shell'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'

// The panel's rule (component-reply-links invariant 15). The panel knows the
// latest link state from the newest of two sources: a successful crate read,
// counted by the read revision (the query's data update count), and the
// answer of the panel's own act, which holds until a read that started after
// it succeeds. The crate's state and the caller's capability come from the
// latest successful crate read and caller identity read. "Asks first" means
// that Create opens the confirmation before it replaces a link.
//
// States: S0 no link known; S1 a link known, its value shown; S2 a link known,
// no value; N the notice "replaced or revoked"; C the confirmation open; F an
// act in flight. N goes with S0 or S2. C and F never hold together: the
// confirmation opens only while no act runs, and Create closes it as the act
// starts.
//
// | Event \ state | S0 | S1 | S2 | N | C | F |
// | --- | --- | --- | --- | --- | --- | --- |
// | Create answer (link L) | S1 with L, asks first from now | S1 with L | S1 with L | notice cleared, S1 with L | cannot happen | ends F; S1 with L, unless the capability was lost or the crate closed at any time during the act, even if it came back: then S2 with L |
// | Newer read names the same link | no change | value stays | no change | notice stays | stays open | no change; the act's answer is newer than this read |
// | Newer read names another link M | S2 with M, asks first | S2 with M, notice "replaced" | S2 with M | notice stays | stays open, still replaces | no change; the act's answer is newer than this read |
// | Newer read names none | no change | S0, notice "revoked" | S0 | notice stays | closes, nothing sent | no change; the act's answer is newer than this read |
// | Own revoke answer | cannot happen | S0, notice "revoked" | S0 | notice stays | cannot happen | ends F; S0 |
// | The crate closes (newer read: closed) | no Create; "Reopen the crate" | Create goes; Revoke stays while a link is known; the close revokes the link, so the same or a later read drops the value with "revoked" | Create goes; Revoke stays while a link is known | notice stays | closes, nothing sent | Create's answer shows no value |
// | The capability is lost | no controls | value dropped for good, also when the capability comes back before React renders; no controls | no controls | notice stays | closes, nothing sent | the answer shows no value, also if the capability comes back before it |
// | Create, with no link known | a fresh crate read first: a link in it opens the confirmation, none creates, a failed read creates nothing | cannot happen | cannot happen | as for S0 | cannot happen | cannot happen: Create is disabled |
// | Late create answer: the panel left its workspace or crate | records nothing | records nothing | records nothing | records nothing | cannot happen | records nothing; the next read shows the link |
//
// The controls and when each is offered. Each one is hidden or disabled once
// its condition ends, and its handler checks the condition again against the
// latest successful reads at the moment it would act:
//
// | Control | Offered while | Hidden or disabled when | Checked again in the handler |
// | --- | --- | --- | --- |
// | Create | the caller may create tasks and the crate is open; disabled while an act runs | the capability is lost, the crate closes, or an act runs | capability, open crate, no act running; a link known now opens the confirmation instead; with no link known, a fresh crate read first, then the same checks |
// | The confirmation's Create | Create is offered and a link is known | as for Create, or no link is known: the confirmation closes | capability, open crate, no act running, a link still known |
// | Revoke | the caller may create tasks and a link is known; disabled while an act runs | the capability is lost, no link is known, or an act runs | capability, a link known, no act running |
// | Copy | a value is shown, which needs the capability | the capability is lost, or a newer read names another link or none | capability, the value still shown, and its link still the latest known link; a failed copy, or a browser with no Clipboard API, says to select the link and copy it; a copy's result counts only for the value it copied |
//
// A read is newer only when its revision is above the revision recorded when
// the act answered, after every read that started before the answer was
// cancelled. A failed read changes no revision, so it says nothing. A failed
// read of the caller's identity counts as a lost capability, as the
// dashboard's capability check counts it. The
// server takes no expected link with a create, so a link made by someone
// else between the fresh read and the create is still replaced; the panel
// cannot close that gap alone.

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
  // The result of the last copy of the shown value. A new value starts fresh.
  const [copied, setCopied] = useState(false)
  const [copyFailed, setCopyFailed] = useState(false)
  // Set while an act is in flight, so a second click sends nothing.
  const acting = useRef(false)
  const mounted = useRef(true)
  // The value shown and the act's answer, for the handlers.
  const shownRef = useRef<Shown | null>(null)
  shownRef.current = shown
  const provenRef = useRef<Proven | null>(null)
  provenRef.current = proven
  // Counts each time creating stopped being offered: the capability was lost
  // or the crate closed. A create that sees the count change shows no value.
  const interruptions = useRef(0)
  // The link of the newest successful read, from the same cache state as the
  // revision. The crate prop is the fallback before the first read lands.
  const cached = queryClient.getQueryData<CrateDetail>(queryKey)
  const readLink = cached ? cached.reply_link : crate.reply_link
  // The latest known link state: an act's answer until a newer read, and the
  // read otherwise.
  const current = proven && revision <= proven.revision ? proven : null
  const link = current ? current.link : readLink
  const open = (cached ?? crate).state === 'open'
  const mayCreate = canAct && open
  const mayRevoke = canAct && Boolean(link)
  // Names the creator. The read runs only when there is a link to name.
  const members = useQuery({ ...workspaceMembersQueryOptions(workspace), enabled: Boolean(workspace && link) })

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  // The conditions at this moment, from the latest successful reads in the
  // cache, not from the last render: a handler can run before React renders
  // a read that just landed.
  const latest = () => {
    const identity = queryClient.getQueryState<CallerIdentity>(callerIdentityQueryOptions(workspace).queryKey)
    const capable = identity?.status === 'success' && (identity.data?.capabilities?.includes('create_tasks') ?? false)
    const read = queryClient.getQueryData<CrateDetail>(queryKey) ?? crate
    const pending = provenRef.current
    const revisionNow = queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0
    const known = pending && revisionNow <= pending.revision ? pending.link : read.reply_link
    return { capable, open: read.state === 'open', known }
  }

  // Counts each change in the query cache after which creating is not
  // offered, and drops a shown value when the capability is lost. It listens
  // to the cache itself, so a loss and a regrant that both land before React
  // renders still count and still drop the value.
  const latestRef = useRef(latest)
  latestRef.current = latest
  useEffect(
    () =>
      queryClient.getQueryCache().subscribe(() => {
        const now = latestRef.current()
        if (!now.capable || !now.open) interruptions.current += 1
        if (!now.capable && shownRef.current) {
          shownRef.current = null
          setShown(null)
        }
      }),
    [queryClient],
  )

  // Capability lost: the value is dropped for good.
  useEffect(() => {
    if (!canAct) setShown(null)
  }, [canAct])

  // The confirmation closes when replacing is no longer offered: the
  // capability is lost, the crate closes, or no link is known.
  useEffect(() => {
    if (confirming && !(mayCreate && link)) setConfirming(false)
  }, [confirming, mayCreate, link])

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

  // Create from the panel: asks first when a link is known now. With no link
  // known, it reads the crate first, so a link that someone else made since
  // the last read is replaced only after the confirmation.
  const requestCreate = async () => {
    let now = latest()
    if (acting.current || !now.capable || !now.open) return
    if (!now.known) {
      acting.current = true
      setBusy(true)
      setError('')
      const before = queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0
      await queryClient.refetchQueries({ queryKey, exact: true })
      acting.current = false
      if (!mounted.current) return
      setBusy(false)
      if ((queryClient.getQueryState(queryKey)?.dataUpdateCount ?? 0) <= before) {
        setError('Conveyor could not read the crate, so it created no link. Try again.')
        return
      }
      now = latest()
      if (!now.capable || !now.open) return
    }
    if (now.known) setConfirming(true)
    else void create(false)
  }

  // `replacing` is true for the confirmation's Create, which replaces a link:
  // it acts only while a link is still known.
  const create = async (replacing: boolean) => {
    setConfirming(false)
    const now = latest()
    if (acting.current || !now.capable || !now.open || (replacing && !now.known)) return
    acting.current = true
    setBusy(true)
    setError('')
    const startedAt = interruptions.current
    try {
      const issued = await createReplyLink(workspace, crate.id)
      // A panel that left its workspace or crate records nothing.
      if (!mounted.current) return
      const { value, ...metadata } = issued
      if (!(await prove(metadata))) return
      // A user who lost the capability, or a crate that closed, while the act
      // ran gets no value, also when it came back before the answer: closing
      // revokes the crate's link.
      const after = latest()
      if (after.capable && after.open && interruptions.current === startedAt) {
        // The ref is written at once, so the cache subscription can drop the
        // value before React renders it.
        const next = { id: issued.id, value }
        shownRef.current = next
        setShown(next)
        setNotice(null)
        setCopied(false)
        setCopyFailed(false)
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
    const now = latest()
    if (acting.current || !now.capable || !now.known) return
    acting.current = true
    setBusy(true)
    setError('')
    try {
      await revokeReplyLink(workspace, crate.id)
      if (!mounted.current) return
      if (!(await prove(null))) return
      // The value shown now, not when Revoke was clicked: a read during the
      // act can already have ended it with its own notice.
      if (shownRef.current) {
        shownRef.current = null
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
  useEffect(() => {
    if (!copied) return
    const timer = window.setTimeout(() => setCopied(false), 1500)
    return () => window.clearTimeout(timer)
  }, [copied])
  // Copies the value only while it is still shown to a caller who may create
  // tasks and is still the latest known link. A browser with no Clipboard
  // API, as in a page that is not a secure context, gets the same message as
  // a refused copy. The result of a copy counts only for the value it copied.
  const copy = () => {
    const value = shownRef.current
    const now = latest()
    if (!value || !now.capable || now.known?.id !== value.id) return
    const stillShown = () => mounted.current && shownRef.current?.id === value.id
    const failed = () => {
      if (!stillShown()) return
      setCopied(false)
      setCopyFailed(true)
    }
    let writing: Promise<void>
    try {
      if (!navigator.clipboard?.writeText) throw new Error('no Clipboard API')
      writing = navigator.clipboard.writeText(`${window.location.origin}/reply#${value.value}`)
    } catch {
      failed()
      return
    }
    void writing.then(() => {
      if (!stillShown()) return
      setCopyFailed(false)
      setCopied(true)
    }, failed)
  }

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
              <Button variant="ghost" size="sm" aria-label={copied ? 'Copied' : 'Copy link'} onClick={copy}>
                {copied ? <Check className="text-primary" /> : <Copy />}
                {copied ? 'Copied' : 'Copy'}
                <span className="sr-only" aria-live="polite">
                  {copied ? 'Copied' : ''}
                </span>
              </Button>
            </div>
            {copyFailed && (
              <p role="alert" className="mt-2 text-xs leading-5 text-failure" data-reply-link-copy-failed>
                The browser did not copy the link. Select the link above and copy it.
              </p>
            )}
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
        {(mayCreate || mayRevoke) && (
          <div className="flex flex-wrap gap-2">
            {mayCreate && (
              <Button size="sm" disabled={busy} onClick={() => void requestCreate()}>
                <Link2 aria-hidden />
                {link ? 'Create a new link' : 'Create a reply link'}
              </Button>
            )}
            {mayRevoke && (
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
      {confirming && mayCreate && link && (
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
              <Button disabled={busy} onClick={() => void create(true)}>
                Create a new link
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </section>
  )
}
