import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import type { CompanionsController, ConfirmKind, DialogState } from './companions-card'
import { ConnectionDialog } from './connection-dialog'

const confirmText: Record<ConfirmKind, { title: string; body: string; action: string; busy: string }> = {
  'rotate-token': {
    title: 'Rotate the token',
    body: 'The current token stops working at once. Conveyor shows the new token one time only.',
    action: 'Rotate token',
    busy: 'Rotating',
  },
  'rotate-webhook': {
    title: 'Rotate the webhook secret',
    body: 'New deliveries use the new secret. Deliveries that already wait keep their old signature. Conveyor shows the new secret one time only.',
    action: 'Rotate webhook secret',
    busy: 'Rotating',
  },
  revoke: {
    title: 'Revoke the connection',
    body: 'Its token stops working at once, and Conveyor sends it no more webhooks. The connection stays in the list as revoked. You cannot undo this.',
    action: 'Revoke',
    busy: 'Revoking',
  },
}

// A confirmation for a rotation or a revocation. It names the connection,
// keeps both buttons in the scrollable panel, and stays open while the
// request waits for its answer.
function ConfirmActionDialog({
  controller,
  state,
}: {
  controller: CompanionsController
  state: Extract<DialogState, { kind: ConfirmKind }>
}) {
  const text = confirmText[state.kind]
  const latest = controller.byID(state.id)
  // A refetch can show the target revoked while the confirmation is open.
  const revokedMeanwhile = latest?.status === 'revoked'
  const noWebhookMeanwhile = state.kind === 'rotate-webhook' && latest !== undefined && !latest.webhook_configured
  const blocked = state.busy || revokedMeanwhile || noWebhookMeanwhile
  const label = `${text.title} of ${state.name}`
  return (
    <Dialog label={label} onClose={controller.close} className="w-[calc(100vw-2rem)] max-w-md">
      <div className="space-y-3 p-4">
        <h2 className="break-words text-base font-medium text-foreground">
          {text.title} of <span className="break-all">{state.name}</span>
        </h2>
        <p className="text-sm text-muted">{text.body}</p>
        {revokedMeanwhile && (
          <p role="alert" className="rounded-md border border-failure/30 bg-failure-soft p-2 text-sm text-failure">
            This connection is now revoked, so you cannot change it.
          </p>
        )}
        {noWebhookMeanwhile && !revokedMeanwhile && (
          <p role="alert" className="rounded-md border border-failure/30 bg-failure-soft p-2 text-sm text-failure">
            This connection has no webhook address now, so it has no signing secret to rotate.
          </p>
        )}
        {state.failure?.message && (
          <p
            role="alert"
            data-dialog-failure={state.failure.uncertain ? 'uncertain' : 'refused'}
            className="rounded-md border border-failure/30 bg-failure-soft p-2 text-sm text-failure"
          >
            {state.failure.message}
          </p>
        )}
        {state.wait && (
          <p role="status" className="text-sm text-muted">
            Wait for Conveyor to answer before you close this dialog.
          </p>
        )}
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button variant="ghost" onClick={controller.close}>
            Cancel
          </Button>
          <Button
            variant={state.kind === 'revoke' ? 'danger' : 'default'}
            disabled={blocked}
            onClick={() => void controller.submit(state)}
          >
            {state.busy ? text.busy : text.action}
          </Button>
        </div>
      </div>
    </Dialog>
  )
}

// The dialog of the act in progress. Nothing renders without the capability:
// a capability loss closes every act dialog and discards its draft.
export function CompanionActDialogs({ controller }: { controller: CompanionsController }) {
  const { dialog } = controller
  if (!controller.allowed || !dialog) return null
  if (dialog.kind === 'create' || dialog.kind === 'edit')
    return <ConnectionDialog controller={controller} state={dialog} />
  return <ConfirmActionDialog controller={controller} state={dialog} />
}
