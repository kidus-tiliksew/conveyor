import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import type { CompanionsController, ConfirmKind, DialogState, MintedValues, ResultDialogState } from './companions-card'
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

// The fixed text of a change whose success answer the card cannot read
// (plain-English profile, DEC-126). It never repeats the server's text.
const resultMade = 'Conveyor made the change. The dashboard cannot read the answer.'
const resultLost: Record<MintedValues, string | null> = {
  none: null,
  token: 'The dashboard did not show the bearer token. Rotate the token to get a new one.',
  webhook: 'The dashboard did not show the webhook signing secret. Rotate the webhook secret to get a new one.',
  both: 'The dashboard did not show the bearer token or the webhook signing secret. Rotate the token to get a new token. Rotate the webhook secret to get a new secret.',
}

// The result of an act that Conveyor completed but whose answer the card
// cannot read. A value that the act minted did not reach the screen, so the
// text says how to get a new one (req-companion-connections AC-1.1, AC-1.3,
// AC-5.2).
function ResultDialog({ controller, state }: { controller: CompanionsController; state: ResultDialogState }) {
  const lost = resultLost[state.minted]
  return (
    <Dialog label="Change complete" onClose={controller.close} className="w-[calc(100vw-2rem)] max-w-md">
      <div className="space-y-3 p-4" data-unreadable-result={state.minted}>
        <h2 className="text-base font-medium text-foreground">Change complete</h2>
        <p className="text-sm text-muted">{resultMade}</p>
        {lost && <p className="text-sm text-muted">{lost}</p>}
        <div className="flex justify-end">
          <Button onClick={controller.close}>Close</Button>
        </div>
      </div>
    </Dialog>
  )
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
  if (dialog.kind === 'result') return <ResultDialog controller={controller} state={dialog} />
  if (dialog.kind === 'create' || dialog.kind === 'edit')
    return <ConnectionDialog controller={controller} state={dialog} />
  return <ConfirmActionDialog controller={controller} state={dialog} />
}
