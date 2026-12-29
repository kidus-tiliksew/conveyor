import { type UseQueryResult, useMutation } from '@tanstack/react-query'
import { Check, RotateCcw } from 'lucide-react'
import { type ReactNode, useEffect, useRef, useState } from 'react'
import { confirmRequirementVersion, confirmSystemDesignVersion } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { RequirementEditImpactPreview } from './requirement-edit-impact'
import { DismissalNoteField } from './version-dismiss-dialog'

type DocumentKind = 'requirement' | 'system_design'

// What one read of a document says about the versions a confirm depends on.
// `pending` holds the versions the server lists as waiting for a decision,
// never versions from the document's history.
interface VersionsRead {
  expected: number
  pending: readonly { version?: number | null }[]
  // False when the version leaves the confirmed text as it is, such as a move.
  // A surface that does not know the text leaves it out.
  edits?: boolean
}

// Everything one confirm sends, taken from one read when the person chose
// Confirm. A later read never changes a part of it.
export interface VersionConfirmTarget {
  workspace: string
  kind: DocumentKind
  id: string
  title: string
  version: number
  expected: number
  lower: number[]
  // The version changes confirmed requirement text, so the person sees what
  // that affects before they confirm.
  preview: boolean
}

interface VersionConfirmRequest {
  workspace: string
  kind: DocumentKind
  id: string
  title: string
  version: number
  // The versions the surface shows, or a read to run before the dialog.
  versions: VersionsRead | (() => Promise<VersionsRead>)
}

function pendingNumbers(pending: VersionsRead['pending']) {
  const numbers = pending.flatMap(({ version }) => (typeof version === 'number' ? [version] : []))
  return [...new Set(numbers)].sort((left, right) => left - right)
}

// The versions that confirming `target` dismisses.
export function lowerPendingVersions(pending: VersionsRead['pending'], target: number) {
  return pendingNumbers(pending).filter((version) => version < target)
}

function versionsKey({ expected, pending }: VersionsRead) {
  return `${expected}:${pendingNumbers(pending).join(',')}`
}

export function confirmTriggerKey(kind: DocumentKind, id: string, version: number | null | undefined) {
  return `${kind}:${id}:${version ?? 0}`
}

// One press of Confirm. The object itself is the identity: an answer that
// belongs to another opening finds another object, or none, and is ignored.
interface Opening {
  trigger: string
  sent: boolean
  readAt: number
  versions?: string
}

interface Sent {
  opening: Opening
  target: VersionConfirmTarget
  place: string
  note: string
  dialog: boolean
}

type Phase =
  | { name: 'closed' }
  | { name: 'reading' }
  | { name: 'failed'; message: string }
  | { name: 'ready'; target: VersionConfirmTarget }
  | { name: 'sending'; target: VersionConfirmTarget; dialog: boolean }
  | { name: 'refused'; target: VersionConfirmTarget; message: string }

const closed: Phase = { name: 'closed' }

type DocumentRead = Pick<UseQueryResult, 'dataUpdatedAt' | 'isFetching' | 'isError' | 'error' | 'refetch'>

export interface VersionConfirm {
  phase: Phase['name']
  // No other act on a proposal can start here while this is true.
  busy: boolean
  // The version whose request runs now.
  sending: VersionConfirmTarget | undefined
  // The version of the last request, whatever became of it.
  lastSent: VersionConfirmTarget | undefined
  failure: string | undefined
  start: (request: VersionConfirmRequest) => void
  close: () => void
  dialog: ReactNode
  // What a refusal without a dialog, or a failed reload, leaves on the page.
  // `version` names the refused version.
  notice: { version?: number; title: string; body: ReactNode } | undefined
}

/**
 * The single confirm of a requirement or design version, for every surface
 * that offers one. A confirm that dismisses earlier pending versions, or that
 * changes confirmed requirement text, asks first. Any other confirm is sent at
 * once.
 *
 * The caller renders `dialog` and `notice` where a failed read of the document
 * does not remove them, so a refusal is still readable after the reload.
 */
export function useVersionConfirm({
  place,
  allowed,
  view = '',
  shown,
  document: read,
  onSend,
  onConfirmed,
  onRefusalClosed,
  refresh,
}: {
  // The card or document this belongs to, with its workspace. Leaving it ends
  // the opening. An element with this `data-confirm-heading` takes the focus
  // when the button that opened the dialog is gone.
  place: string
  allowed: boolean
  // The part of the place on screen. Leaving it ends an opening not sent yet.
  view?: string
  // What the surface shows now: null when it shows no version to confirm, and
  // undefined when it does not know. `at` is when a separate read answered.
  shown?: (VersionsRead & { at?: number }) | null
  // The read that must succeed after a refusal before the next act. A surface
  // that already waits for its own read leaves it out.
  document?: DocumentRead
  onSend?: () => void
  onConfirmed?: (target: VersionConfirmTarget) => void
  // Runs once when a dialog that shows a refusal goes away, for reads that
  // could remove the surface and its dialog before the person has read it.
  onRefusalClosed?: (target: VersionConfirmTarget) => void
  // Runs after every answer. `here` is false when the person has moved on, and
  // `refusalOpen` is true while a dialog shows the refusal.
  refresh: (target: VersionConfirmTarget, at: { here: boolean; refusalOpen: boolean }) => Promise<unknown>
}): VersionConfirm {
  const scope = `${place}\n${allowed}`
  // State alone would let a second click in before React renders again.
  const opening = useRef<Opening | null>(null)
  const [state, setState] = useState<{ scope: string; phase: Phase }>({ scope, phase: closed })
  const phase = state.scope === scope ? state.phase : closed
  const show = (next: Phase) => setState({ scope, phase: next })
  const [refusal, setRefusal] = useState<{ scope: string; version: number; message: string } | null>(null)
  const [reload, setReload] = useState<{ place: string; since: number } | null>(null)
  const returnFocus = useRef<string | null>(null)
  const focusedRefusal = useRef<unknown>(null)
  const openRefusal = useRef<VersionConfirmTarget | null>(null)
  const refusalClosed = useRef(onRefusalClosed)
  refusalClosed.current = onRefusalClosed
  const endRefusal = useRef(() => {
    const target = openRefusal.current
    openRefusal.current = null
    if (target) refusalClosed.current?.(target)
  })

  const close = () => {
    if (!opening.current || phase.name === 'sending') return
    returnFocus.current = opening.current.trigger
    opening.current = null
    show(closed)
    endRefusal.current()
  }

  useEffect(
    () => () => {
      opening.current = null
      endRefusal.current()
      setState({ scope, phase: closed })
      setRefusal(null)
    },
    [scope],
  )
  const dropUnsent = useRef(() => {})
  dropUnsent.current = () => {
    if (!opening.current || opening.current.sent) return
    opening.current = null
    show(closed)
  }
  useEffect(() => () => dropUnsent.current(), [view])

  // A reload can show that the list in the dialog is out of date. The person
  // then starts again from the new versions.
  const shownVersions = shown ? versionsKey(shown) : shown
  const shownAt = shown?.at
  useEffect(() => {
    const own = opening.current
    if (!own?.versions || shownVersions === undefined) return
    if (shownAt !== undefined && shownAt <= own.readAt) return
    if (shownVersions !== own.versions) dropUnsent.current()
  }, [shownVersions, shownAt])

  const send = useMutation({
    mutationFn: ({ target, note }: Sent) =>
      target.kind === 'requirement'
        ? confirmRequirementVersion(target.workspace, target.id, target.version, target.expected, note)
        : confirmSystemDesignVersion(target.workspace, target.id, target.version, target.expected, note),
    // The note stays in memory no longer than its request.
    gcTime: 0,
    onSuccess: (_answer, sent) => {
      onConfirmed?.(sent.target)
      if (opening.current !== sent.opening) return
      if (sent.dialog) returnFocus.current = sent.opening.trigger
      opening.current = null
      show(closed)
    },
    onError: (error, sent) => {
      if (opening.current !== sent.opening) return
      const message = errorMessage(error, 'Could not confirm this version.')
      if (read) setReload({ place: sent.place, since: read.dataUpdatedAt })
      if (sent.dialog) {
        openRefusal.current = sent.target
        return show({ name: 'refused', target: sent.target, message })
      }
      opening.current = null
      setRefusal({ scope, version: sent.target.version, message })
      show(closed)
    },
    // The request belongs to the workspace it was sent in, so that workspace's
    // reads refresh even when the person has moved on.
    onSettled: (_answer, _error, sent) =>
      refresh(sent.target, { here: sent.place === place, refusalOpen: openRefusal.current === sent.target }),
  })
  const reloading = Boolean(read && reload?.place === place && read.dataUpdatedAt === reload.since)
  // The failure stays while the next read runs, so its button keeps the focus.
  const reloadFailed = reloading && read?.isError
  const settling = send.isPending && send.variables.place === place
  const busy = phase.name !== 'closed' || reloading || settling

  const submit = (target: VersionConfirmTarget, note: string, dialog: boolean) => {
    const own = opening.current
    if (!own || own.sent) return
    own.sent = true
    show({ name: 'sending', target, dialog })
    onSend?.()
    send.mutate({ opening: own, target, place, note, dialog })
  }

  const start = async ({ versions, ...document }: VersionConfirmRequest) => {
    if (opening.current || busy || !allowed) return
    const own: Opening = {
      trigger: confirmTriggerKey(document.kind, document.id, document.version),
      sent: false,
      readAt: 0,
    }
    opening.current = own
    setRefusal(null)
    let answer: VersionsRead
    if (typeof versions === 'function') {
      show({ name: 'reading' })
      try {
        answer = await versions()
        if (!pendingNumbers(answer.pending).includes(document.version))
          throw new Error(`Version ${document.version} is no longer waiting for a decision.`)
      } catch (error) {
        if (opening.current !== own) return
        const reason = errorMessage(error, 'Could not load this document.')
        // Some server errors have no full stop, and the next step follows them.
        const sentence = /[.!?]$/.test(reason) ? reason : `${reason}.`
        show({ name: 'failed', message: `${sentence} Cancel and choose Confirm again.` })
        return
      }
      if (opening.current !== own) return
    } else answer = versions
    own.readAt = Date.now()
    own.versions = versionsKey(answer)
    const target: VersionConfirmTarget = {
      ...document,
      expected: answer.expected,
      lower: lowerPendingVersions(answer.pending, document.version),
      preview: document.kind === 'requirement' && answer.expected > 0 && answer.edits !== false,
    }
    if (target.lower.length === 0 && !target.preview) submit(target, '', false)
    else show({ name: 'ready', target })
  }

  useEffect(() => {
    const trigger = returnFocus.current
    if (!trigger || phase.name !== 'closed') return
    returnFocus.current = null
    const button = document.querySelector<HTMLButtonElement>(`[data-confirm-trigger="${CSS.escape(trigger)}"]`)
    if (button && !button.disabled && button.getClientRects().length > 0) button.focus()
    else document.querySelector<HTMLElement>(`[data-confirm-heading="${CSS.escape(place)}"]`)?.focus()
  })

  const inline = refusal?.scope === scope ? refusal : null
  const dialogTarget =
    phase.name === 'ready' || phase.name === 'refused' || (phase.name === 'sending' && phase.dialog)
      ? phase.target
      : undefined
  return {
    phase: phase.name,
    busy,
    sending: settling ? send.variables.target : undefined,
    lastSent: send.variables?.place === place ? send.variables.target : undefined,
    failure: phase.name === 'failed' ? phase.message : undefined,
    start: (request) => void start(request),
    close,
    dialog: dialogTarget && (
      <VersionConfirmDialog
        target={dialogTarget}
        sending={phase.name === 'sending'}
        refusal={phase.name === 'refused' ? phase.message : undefined}
        onClose={close}
        onConfirm={(note) => submit(dialogTarget, note, true)}
      />
    ),
    notice:
      inline || reloadFailed
        ? {
            version: inline?.version,
            title: inline ? `Version ${inline.version} was not confirmed` : 'The latest versions did not load',
            body: (
              <div className="space-y-2">
                {inline && (
                  <ConfirmAlert
                    className="text-xs text-failure"
                    takeFocus={() => {
                      const active = document.activeElement
                      const lost = !active || active === document.body
                      // The reload can move the message. It then takes the
                      // focus again only when the move lost it.
                      if (focusedRefusal.current === inline) return lost
                      focusedRefusal.current = inline
                      // A person who already types elsewhere keeps the focus.
                      return lost || !active.matches('input, textarea, select, [contenteditable="true"]')
                    }}
                  >
                    {inline.message}
                  </ConfirmAlert>
                )}
                {reloadFailed && (
                  <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-failure">
                    <span>
                      {errorMessage(read?.error, 'Could not load this document.')} Refresh it before you confirm again.
                    </span>
                    <Button
                      variant="secondary"
                      size="sm"
                      aria-disabled={read?.isFetching}
                      onClick={() => !read?.isFetching && void read?.refetch()}
                    >
                      <RotateCcw aria-hidden /> Refresh
                    </Button>
                  </div>
                )}
              </div>
            ),
          }
        : undefined,
  }
}

export function VersionConfirmNotice({ notice }: { notice: NonNullable<VersionConfirm['notice']> }) {
  return (
    <div className="mb-3 space-y-1 rounded-lg border border-border bg-card px-4 py-3.5">
      <p className="text-sm font-medium">{notice.title}</p>
      {notice.body}
    </div>
  )
}

function always() {
  return true
}

export function ConfirmAlert({
  className,
  takeFocus = always,
  children,
}: {
  className?: string
  takeFocus?: () => boolean
  children: ReactNode
}) {
  const alert = useRef<HTMLParagraphElement>(null)
  const take = useRef(takeFocus)
  useEffect(() => {
    if (take.current()) alert.current?.focus()
  }, [])
  return (
    <p ref={alert} role="alert" tabIndex={-1} className={`break-words outline-none ${className ?? ''}`}>
      {children}
    </p>
  )
}

function VersionConfirmDialog({
  target,
  sending,
  refusal,
  onClose,
  onConfirm,
}: {
  target: VersionConfirmTarget
  sending: boolean
  refusal: string | undefined
  onClose: () => void
  onConfirm: (note: string) => void
}) {
  const [note, setNote] = useState('')
  const [fresh, setFresh] = useState(!target.preview)
  return (
    <Dialog
      label={`Confirm version ${target.version} of ${target.title}`}
      className={target.preview && !refusal ? 'max-w-2xl' : undefined}
      onClose={onClose}
    >
      <div className="border-b border-border px-5 py-4">
        <h2 className="font-semibold">
          {refusal ? `Version ${target.version} was not confirmed` : `Confirm version ${target.version}?`}
        </h2>
        <p className="mt-1 break-words text-sm text-muted">{target.title}</p>
      </div>
      {refusal ? (
        <div className="space-y-4 px-5 py-4">
          <ConfirmAlert className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">{refusal}</ConfirmAlert>
          <div className="flex justify-end">
            <Button variant="secondary" onClick={onClose}>
              Close
            </Button>
          </div>
        </div>
      ) : (
        <div className="space-y-4 px-5 py-4">
          {target.preview && !sending && (
            <RequirementEditImpactPreview
              edit={{
                workspace: target.workspace,
                id: target.id,
                base: target.expected,
                candidate: { version: target.version },
              }}
              onFresh={setFresh}
            />
          )}
          {target.lower.length > 0 && (
            <>
              <div className="text-sm leading-6 text-muted">
                <p>Confirming version {target.version} dismisses each earlier version that waits for a decision:</p>
                <ul aria-label="Versions to dismiss" className="my-2 list-disc pl-5 font-medium text-foreground">
                  {target.lower.map((version) => (
                    <li key={version}>Version {version}</li>
                  ))}
                </ul>
                <p>These versions will stay in history. You can never confirm them.</p>
              </div>
              <DismissalNoteField
                label="Why are you dismissing earlier versions?"
                value={note}
                onChange={setNote}
                disabled={sending}
              />
            </>
          )}
          <div className="flex justify-end gap-2">
            <Button variant="secondary" disabled={sending} onClick={onClose}>
              Cancel
            </Button>
            <Button disabled={sending || !fresh} onClick={() => onConfirm(note)}>
              <Check /> {sending ? 'Confirming…' : `Confirm version ${target.version}`}
            </Button>
          </div>
        </div>
      )}
    </Dialog>
  )
}
