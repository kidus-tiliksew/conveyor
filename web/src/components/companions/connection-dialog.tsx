import { useQuery } from '@tanstack/react-query'
import { type FormEvent, useEffect, useId } from 'react'
import {
  type CompanionConnection,
  companionCapabilities,
  companionEventTypes,
  companionNameProblem,
  companionStages,
  companionWebhookURLProblem,
} from '../../lib/companions'
import { workspaceMembersQueryOptions } from '../app-shell'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Input, Select } from '../ui/input'
import {
  type CompanionsController,
  type ConnectionDraft,
  createOf,
  type DialogFailure,
  type DialogState,
  draftOf,
  updateOf,
} from './companions-card'

const capabilityLabels: Record<string, string> = {
  forum_participate: 'Take part in the Forum',
  claim_work: 'Claim work orders',
  request_changes: 'Request changes in review',
}

const stageLabels: Record<string, string> = {
  plan: 'Plan',
  implement: 'Implement',
  verify: 'Verify',
  review: 'Review',
  risk: 'Risk',
}

const eventLabels: Record<string, string> = {
  'forum.thread_created': 'A Forum thread starts',
  'forum.comment_created': 'A Forum comment is added',
  'work_order.claimable': 'A work order can be claimed',
  'gate.resolved': 'A gate is decided',
}

// The client checks run before a request. The server checks every field again.
function clientProblems(draft: ConnectionDraft): Record<string, string> | null {
  const fields: Record<string, string> = {}
  const name = companionNameProblem(draft.name)
  if (name === 'empty') fields.name = 'Enter a name.'
  if (name === 'long') fields.name = 'Use at most 120 characters in the name.'
  // Name uniqueness is the server's check: a list read can be out of date,
  // so the server's 409 name_conflict decides and shows on this field.
  const url = companionWebhookURLProblem(draft.webhook_url.trim())
  if (url === 'long') fields.webhook_url = 'Use at most 2,048 characters in the webhook address.'
  if (url === 'not_https') fields.webhook_url = 'Use an address that starts with https://.'
  if (url === 'user_info') fields.webhook_url = 'Remove the user name and password from the address.'
  return Object.keys(fields).length > 0 ? fields : null
}

function toggle(values: string[], value: string, on: boolean, order: readonly string[]) {
  const next = new Set(values)
  if (on) next.add(value)
  else next.delete(value)
  return order.filter((entry) => next.has(entry))
}

function FieldError({ id, message }: { id: string; message?: string }) {
  if (!message) return null
  return (
    <p id={id} className="mt-1 text-xs text-failure" data-field-error>
      {message}
    </p>
  )
}

function CheckGroup({
  legend,
  hint,
  options,
  labels,
  values,
  disabled,
  error,
  errorId,
  onChange,
}: {
  legend: string
  hint?: string
  options: readonly string[]
  labels: Record<string, string>
  values: string[]
  disabled: boolean
  error?: string
  errorId: string
  onChange: (values: string[]) => void
}) {
  return (
    <fieldset className="min-w-0" aria-describedby={error ? errorId : undefined}>
      <legend className="text-sm font-medium text-foreground">{legend}</legend>
      {hint && <p className="mt-0.5 text-xs text-muted">{hint}</p>}
      <div className="mt-2 grid gap-1.5 sm:grid-cols-2">
        {options.map((option) => (
          <label key={option} className="flex min-w-0 items-start gap-2 text-sm">
            <input
              type="checkbox"
              className="mt-0.5 shrink-0"
              checked={values.includes(option)}
              disabled={disabled}
              onChange={(event) => onChange(toggle(values, option, event.target.checked, options))}
            />
            <span className="min-w-0 break-words">
              {labels[option] ?? option}
              <code className="block text-xs text-faint [overflow-wrap:anywhere]">{option}</code>
            </span>
          </label>
        ))}
      </div>
      <FieldError id={errorId} message={error} />
    </fieldset>
  )
}

function OwnerPicker({
  workspace,
  value,
  current,
  disabled,
  error,
  errorId,
  onChange,
}: {
  workspace: string
  value: string
  current: CompanionConnection
  disabled: boolean
  error?: string
  errorId: string
  onChange: (value: string) => void
}) {
  const id = useId()
  const members = useQuery(workspaceMembersQueryOptions(workspace))
  // A pending owner choice that the operator list no longer confirms, after
  // a failed or a changed read, goes back to the current owner. The form
  // then shows the owner that a save keeps, and never an invented choice.
  const confirmed =
    members.isSuccess && members.data.some((member) => member.role === 'operator' && member.user_id === value)
  useEffect(() => {
    if (members.isPending || value === current.owner_user_id || confirmed) return
    onChange(current.owner_user_id)
  }, [members.isPending, value, current.owner_user_id, confirmed, onChange])
  if (members.isPending) return <p className="text-sm text-muted">Conveyor is reading the workspace operators.</p>
  if (members.isError)
    return (
      <div className="text-sm text-muted" data-owner-picker-failed>
        <p>
          Conveyor could not read the workspace operators. The owner stays{' '}
          {current.owner_display_name || current.owner_user_id}.
        </p>
        <Button type="button" size="sm" variant="ghost" onClick={() => void members.refetch()}>
          Try again
        </Button>
      </div>
    )
  const operators = members.data.filter((member) => member.role === 'operator')
  const known = operators.some((member) => member.user_id === current.owner_user_id)
  return (
    <div className="min-w-0">
      <label htmlFor={id} className="text-sm font-medium text-foreground">
        Owner
      </label>
      <p className="mt-0.5 text-xs text-muted">The owner must stay an active operator, or the token stops working.</p>
      <Select
        id={id}
        className="mt-1"
        value={value}
        disabled={disabled}
        aria-describedby={error ? errorId : undefined}
        onChange={(event) => onChange(event.target.value)}
      >
        {!known && <option value={current.owner_user_id}>{current.owner_display_name || current.owner_user_id}</option>}
        {operators.map((member) => (
          <option key={member.user_id} value={member.user_id}>
            {member.display_name || member.email || member.user_id}
          </option>
        ))}
      </Select>
      <FieldError id={errorId} message={error} />
    </div>
  )
}

// The create and edit form. It shows refusals in place, keeps the draft, and
// stays open while a request waits for its answer.
export function ConnectionDialog({
  controller,
  state,
}: {
  controller: CompanionsController
  state: Extract<DialogState, { kind: 'create' } | { kind: 'edit' }>
}) {
  const ids = useId()
  const editing = state.kind === 'edit'
  const latest = editing ? controller.byID(state.id) : undefined
  // A refetch can show that the connection changed while the form is open.
  const revokedMeanwhile = editing && latest?.status === 'revoked'
  const changedMeanwhile =
    editing && latest !== undefined && !revokedMeanwhile && latest.updated_at !== state.base.updated_at
  const failure: DialogFailure | null = state.failure
  const setDraft = (draft: ConnectionDraft) =>
    controller.setDialog({ ...state, draft, failure: state.failure ? { ...state.failure, fields: {} } : null })
  const errorId = (field: string) => `${ids}-${field}-error`
  const fieldError = (field: string) => failure?.fields?.[field]
  const disabled = state.busy

  const submit = (event: FormEvent) => {
    event.preventDefault()
    if (state.busy || revokedMeanwhile || changedMeanwhile) return
    const problems = clientProblems(state.draft)
    if (problems) {
      controller.setDialog({ ...state, failure: { fields: problems } })
      return
    }
    if (state.kind === 'create') {
      void controller.submit(state, createOf(state.draft))
      return
    }
    const update = updateOf(state.base, state.draft)
    if (Object.keys(update).length === 0) {
      controller.setDialog({ ...state, failure: { message: 'Change at least one field before you save.' } })
      return
    }
    void controller.submit(state, update)
  }

  const title = editing ? `Edit ${state.base.name}` : 'Add a companion connection'
  return (
    <Dialog label={title} onClose={controller.close} className="w-[calc(100vw-2rem)] max-w-xl">
      <form aria-label={title} onSubmit={submit} className="space-y-4 p-4" noValidate>
        <h2 className="break-words text-base font-medium text-foreground">{title}</h2>
        {!editing && (
          <p className="text-sm text-muted">
            Conveyor shows the new token one time only, after you add the connection.
          </p>
        )}
        {revokedMeanwhile && (
          <p role="alert" className="rounded-md border border-failure/30 bg-failure-soft p-2 text-sm text-failure">
            This connection is now revoked, so you cannot save changes.
          </p>
        )}
        {changedMeanwhile && latest && (
          <div
            role="alert"
            className="space-y-2 rounded-md border border-attention/30 bg-attention-soft p-2 text-sm text-attention"
          >
            <p>Someone changed this connection after you opened the form. Load the new values before you save.</p>
            <Button
              type="button"
              size="sm"
              variant="secondary"
              disabled={disabled}
              onClick={() => controller.setDialog({ ...state, base: latest, draft: draftOf(latest), failure: null })}
            >
              Load the new values
            </Button>
          </div>
        )}
        <div className="min-w-0">
          <label htmlFor={`${ids}-name`} className="text-sm font-medium text-foreground">
            Name
          </label>
          <Input
            id={`${ids}-name`}
            className="mt-1"
            value={state.draft.name}
            disabled={disabled}
            aria-invalid={Boolean(fieldError('name'))}
            aria-describedby={fieldError('name') ? errorId('name') : undefined}
            onChange={(event) => setDraft({ ...state.draft, name: event.target.value })}
          />
          <FieldError id={errorId('name')} message={fieldError('name')} />
        </div>
        {editing && (
          <OwnerPicker
            workspace={controller.workspace}
            value={state.draft.owner_user_id}
            current={state.base}
            disabled={disabled}
            error={fieldError('owner_user_id')}
            errorId={errorId('owner_user_id')}
            onChange={(owner_user_id) => setDraft({ ...state.draft, owner_user_id })}
          />
        )}
        <CheckGroup
          legend="Capabilities"
          hint="A companion can never hold an operator capability."
          options={companionCapabilities}
          labels={capabilityLabels}
          values={state.draft.capabilities}
          disabled={disabled}
          error={fieldError('capabilities')}
          errorId={errorId('capabilities')}
          onChange={(capabilities) => setDraft({ ...state.draft, capabilities })}
        />
        <CheckGroup
          legend="Stages it can claim"
          hint="Plan admits work orders at the spec stage. With no stage, the companion can claim no work order."
          options={companionStages}
          labels={stageLabels}
          values={state.draft.allowed_stages}
          disabled={disabled}
          error={fieldError('allowed_stages')}
          errorId={errorId('allowed_stages')}
          onChange={(allowed_stages) => setDraft({ ...state.draft, allowed_stages })}
        />
        <div className="min-w-0">
          <label htmlFor={`${ids}-webhook`} className="text-sm font-medium text-foreground">
            Webhook address
          </label>
          <p className="mt-0.5 text-xs text-muted">
            Optional. Use an HTTPS address. Leave it empty to send no webhooks.
            {editing && state.base.webhook_url
              ? ' Clear it to remove the webhook and its signing secret.'
              : ' Conveyor shows a new signing secret one time only when you add an address.'}
          </p>
          <Input
            id={`${ids}-webhook`}
            className="mt-1"
            type="url"
            inputMode="url"
            placeholder="https://"
            value={state.draft.webhook_url}
            disabled={disabled}
            aria-invalid={Boolean(fieldError('webhook_url'))}
            aria-describedby={fieldError('webhook_url') ? errorId('webhook_url') : undefined}
            onChange={(event) => setDraft({ ...state.draft, webhook_url: event.target.value })}
          />
          <FieldError id={errorId('webhook_url')} message={fieldError('webhook_url')} />
        </div>
        <CheckGroup
          legend="Events"
          hint="Conveyor sends these events to the webhook and to the events feed."
          options={companionEventTypes}
          labels={eventLabels}
          values={state.draft.subscribed_event_types}
          disabled={disabled}
          error={fieldError('subscribed_event_types')}
          errorId={errorId('subscribed_event_types')}
          onChange={(subscribed_event_types) => setDraft({ ...state.draft, subscribed_event_types })}
        />
        {failure?.message && (
          <p
            role="alert"
            data-dialog-failure={failure.uncertain ? 'uncertain' : 'refused'}
            className="rounded-md border border-failure/30 bg-failure-soft p-2 text-sm text-failure"
          >
            {failure.message}
          </p>
        )}
        {state.wait && (
          <p role="status" className="text-sm text-muted">
            Wait for Conveyor to answer before you close this form.
          </p>
        )}
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button type="button" variant="ghost" onClick={controller.close} disabled={false}>
            Cancel
          </Button>
          <Button type="submit" disabled={disabled || revokedMeanwhile || changedMeanwhile}>
            {state.busy ? 'Saving' : editing ? 'Save changes' : 'Add connection'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
