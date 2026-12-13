import { useBlocker } from '@tanstack/react-router'
import { Check, Copy } from 'lucide-react'
import { useCallback, useEffect, useRef, useState } from 'react'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { type CompanionsController, dialogBusy, type SecretOrigin, type SecretState } from './companions-card'

const originText: Record<SecretOrigin, string> = {
  create: 'Conveyor made the connection.',
  token: 'Conveyor rotated the token. The old token does not work now.',
  webhook: 'Conveyor rotated the webhook signing secret.',
  edit: 'Conveyor saved the webhook address and made its signing secret.',
}

// One value with its own copy control. A failed copy leaves the value on the
// screen with a short note, so the operator can copy it by hand.
function SecretValue({ label, value }: { label: string; value: string }) {
  const [copy, setCopy] = useState<'idle' | 'copied' | 'failed'>('idle')
  useEffect(() => {
    if (copy !== 'copied') return
    const timer = window.setTimeout(() => setCopy('idle'), 1500)
    return () => window.clearTimeout(timer)
  }, [copy])
  return (
    <div className="min-w-0 space-y-1.5">
      <p className="text-sm font-medium text-foreground">{label}</p>
      {/* The value wraps inside its own box, so a long value never widens the page. */}
      <code
        data-secret-value={label}
        className="block max-h-40 min-w-0 select-all overflow-y-auto break-all rounded-md border border-border bg-raised p-2 font-mono text-xs text-foreground"
      >
        {value}
      </code>
      <div className="flex flex-wrap items-center gap-2">
        <Button
          size="sm"
          variant="secondary"
          aria-label={`Copy ${label.toLowerCase()}`}
          onClick={() => {
            const clipboard = navigator.clipboard
            if (!clipboard) {
              setCopy('failed')
              return
            }
            void clipboard.writeText(value).then(
              () => setCopy('copied'),
              () => setCopy('failed'),
            )
          }}
        >
          {copy === 'copied' ? <Check /> : <Copy />}
          {copy === 'copied' ? 'Copied' : 'Copy'}
        </Button>
        <span role="status" className="text-xs text-muted">
          {copy === 'failed' ? 'Conveyor could not copy the value. Select it and copy it by hand.' : ''}
        </span>
      </div>
    </div>
  )
}

// One dialog holds both views: the values and, on a route change, the
// leave question. One dialog owns the page scroll lock, so the lock ends
// when the values are erased and the navigation goes on.
function SecretDialog({
  secret,
  leaving,
  onDone,
  onStay,
}: {
  secret: SecretState
  leaving: boolean
  onDone: () => void
  onStay: () => void
}) {
  const contentRef = useRef<HTMLDivElement>(null)
  // A click on the overlay moves focus out of the panel, and a swap of the
  // dialog's contents removes the focused control. Focus returns to the
  // panel only when it left the panel.
  const keepFocus = useCallback(() => {
    const panel = contentRef.current?.closest<HTMLElement>('[role="dialog"]')
    if (panel && !panel.contains(document.activeElement)) panel.focus()
  }, [])
  // The swap between the values and the leave question is the trigger.
  useEffect(keepFocus, [leaving, keepFocus])
  return (
    // While the values are shown, Escape and a click outside the panel do
    // nothing: only Done erases them (req-companion-connections AC-1.1,
    // AC-1.3, AC-5.2). On the leave question they mean Stay.
    <Dialog
      label={leaving ? 'Leave this page' : `One-time values of ${secret.name}`}
      onClose={leaving ? onStay : keepFocus}
      className="w-[calc(100vw-2rem)] max-w-lg"
    >
      {leaving ? (
        <div ref={contentRef} className="space-y-3 p-4" data-secret-leave>
          <h2 className="text-base font-medium text-foreground">Leave this page?</h2>
          <p className="text-sm text-muted">
            The one-time values are still on the screen. If you leave, Conveyor erases them and cannot show them again.
          </p>
          <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
            <Button variant="ghost" onClick={onStay}>
              Stay on this page
            </Button>
            {/* Leave erases the values. The page then lets the navigation go on. */}
            <Button variant="danger" onClick={onDone}>
              Leave and erase the values
            </Button>
          </div>
        </div>
      ) : (
        <div ref={contentRef} className="space-y-4 p-4" data-secret-dialog={secret.origin}>
          <h2 className="break-words text-base font-medium text-foreground">
            Copy the values for <span className="break-all">{secret.name}</span>
          </h2>
          <p className="text-sm text-muted">
            {originText[secret.origin]} Conveyor shows these values one time only. After you close this dialog, you
            cannot see them again. To get a new value, rotate it.
          </p>
          {secret.values.bearer_token && <SecretValue label="Bearer token" value={secret.values.bearer_token} />}
          {secret.values.webhook_secret && (
            <SecretValue label="Webhook signing secret" value={secret.values.webhook_secret} />
          )}
          <div className="flex justify-end">
            <Button onClick={onDone}>Done</Button>
          </div>
        </div>
      )}
    </Dialog>
  )
}

// The page-level owner of the one-time values. It stays mounted outside the
// capability-gated card, so a lost capability or a failed identity read
// keeps a dialog already shown until the operator dismisses it. A route
// change waits for an act in progress, then asks before it erases the values.
export function CompanionSecretDialog({ controller }: { controller: CompanionsController }) {
  const { secret, dialog } = controller
  const busy = dialogBusy(dialog)
  const live = useRef({ busy, secret })
  live.current = { busy, secret }
  // Stable callbacks read the live state, so the router keeps one blocker.
  const shouldBlockFn = useCallback(() => live.current.busy || live.current.secret !== null, [])
  const enableBeforeUnload = useCallback(() => live.current.secret !== null, [])
  const blocker = useBlocker({ shouldBlockFn, enableBeforeUnload, withResolver: true })
  const blocked = blocker.status === 'blocked'
  // A navigation blocked only by a request in progress continues once the
  // answer arrives and no secret is on the screen.
  useEffect(() => {
    if (blocked && !busy && !secret) blocker.proceed?.()
  }, [blocked, busy, secret, blocker])
  if (!secret) return null
  return (
    <SecretDialog
      secret={secret}
      leaving={blocked && !busy}
      onDone={controller.dismissSecret}
      onStay={() => blocker.reset?.()}
    />
  )
}
