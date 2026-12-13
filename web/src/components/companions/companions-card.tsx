import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link2, Plus, RefreshCw } from 'lucide-react'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  type CompanionAgent,
  type CompanionConnection,
  type CompanionCreateInput,
  type CompanionIssued,
  CompanionRequestError,
  type CompanionSecrets,
  type CompanionUpdateInput,
  companionAgentsQueryKey,
  companionsQueryKey,
  createCompanion,
  fetchCompanionAgents,
  fetchCompanions,
  revokeCompanion,
  rotateCompanionToken,
  rotateCompanionWebhookSecret,
  trimCompanionName,
  updateCompanion,
} from '../../lib/companions'
import { callerIdentityQueryOptions } from '../app-shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'

// The Companions card of the Workspace page (component-companions v2;
// req-companion-connections AC-5.1, AC-5.2; req-security-boundaries AC-2.9).
// The page owns the controller, so the one-time secret dialog lives outside
// the capability-gated card: a tab switch, a configuration read, or a lost
// capability never drops a secret already shown, and nothing ever shows it
// again after dismissal. The server stays the authority for every act.

export type ConnectionDraft = {
  name: string
  capabilities: string[]
  allowed_stages: string[]
  subscribed_event_types: string[]
  webhook_url: string
  owner_user_id: string
}

// A refusal or a client check, shown in the open dialog. `fields` maps a form
// field to its explanation; `message` is a form-level explanation.
export interface DialogFailure {
  message?: string
  fields?: Record<string, string>
  // A request with no answer: the outcome is unknown.
  uncertain?: boolean
}

export type ConfirmKind = 'rotate-token' | 'rotate-webhook' | 'revoke'

// The dialog of one act: its form or confirmation, its request state, and
// its failure.
export type ActDialogState =
  | { kind: 'create'; draft: ConnectionDraft; busy: boolean; failure: DialogFailure | null; wait: boolean }
  | {
      kind: 'edit'
      id: string
      base: CompanionConnection
      draft: ConnectionDraft
      busy: boolean
      failure: DialogFailure | null
      wait: boolean
    }
  | { kind: ConfirmKind; id: string; name: string; busy: boolean; failure: DialogFailure | null; wait: boolean }

// The one-time values that an act mints: none, the bearer token, the webhook
// signing secret, or both.
export type MintedValues = 'none' | 'token' | 'webhook' | 'both'

// The result of an act whose success answer the card cannot read. The server
// made the change, so the card shows fixed text and never sends the act
// again. It holds no draft, no answer, and no value.
export interface ResultDialogState {
  kind: 'result'
  minted: MintedValues
}

export type DialogState = ActDialogState | ResultDialogState

// Whether the open dialog waits for the answer of its act.
export function dialogBusy(dialog: DialogState | null) {
  return dialog !== null && dialog.kind !== 'result' && dialog.busy
}

export type SecretOrigin = 'create' | 'token' | 'webhook' | 'edit'

export interface SecretState {
  // The workspace whose connection minted the values.
  workspace: string
  origin: SecretOrigin
  name: string
  values: CompanionSecrets
}

export type CompanionsController = ReturnType<typeof useCompanionsController>

export function emptyDraft(): ConnectionDraft {
  return {
    name: '',
    capabilities: [],
    allowed_stages: [],
    subscribed_event_types: [],
    webhook_url: '',
    owner_user_id: '',
  }
}

export function draftOf(connection: CompanionConnection): ConnectionDraft {
  return {
    name: connection.name,
    capabilities: [...connection.capabilities],
    allowed_stages: [...connection.allowed_stages],
    subscribed_event_types: [...connection.subscribed_event_types],
    webhook_url: connection.webhook_url ?? '',
    owner_user_id: connection.owner_user_id,
  }
}

const generalFailure = 'Conveyor could not complete the request. Try again.'

// The card's own explanation for each field a validation refusal names. The
// card never shows the server's text.
const fieldExplanations: Record<string, string> = {
  name: 'Use a name of 1 to 120 characters that no other connection in this workspace uses.',
  capabilities: 'Choose only the capabilities in this list.',
  allowed_stages: 'Choose only the stages in this list.',
  subscribed_event_types: 'Choose only the events in this list.',
  webhook_url: 'Use an HTTPS address of at most 2,048 characters on a public host, with no user name or password.',
  owner_user_id: 'Choose an owner who is an active operator of this workspace.',
}

const signingKeyMissingOnSave =
  'This server cannot keep a webhook signing secret, because webhook signing is not set up. Remove the webhook address, or ask the server administrator to set it up.'
const signingKeyMissingOnRotate =
  'This server cannot make a webhook signing secret, because webhook signing is not set up. Nothing changed.'
const requestRefused = 'Conveyor refused the request. Check the fields and try again. Nothing was saved.'

// The uncertain-outcome text for each act: what possibly happened, and how
// to get a value that did not arrive. Conveyor never sends the act again by
// itself, and a secret that did not arrive cannot be shown later.
const uncertainOutcome: Record<ActDialogState['kind'], string> = {
  create:
    'the connection was possibly made. Conveyor did not try again. If the new connection shows in the list, rotate its token to get one that you can copy.',
  edit: 'the changes were possibly saved. Conveyor did not try again. If you added a webhook address, rotate the webhook secret to get one that you can copy.',
  'rotate-token':
    'the token possibly changed. Conveyor did not try again. Rotate the token again to get one that you can copy.',
  'rotate-webhook':
    'the webhook secret possibly changed. Conveyor did not try again. Rotate it again to get one that you can copy.',
  revoke: 'the connection was possibly revoked. Conveyor did not try again. The list shows what Conveyor has now.',
}

function failureFor(kind: ActDialogState['kind'], error: unknown): DialogFailure {
  if (!(error instanceof CompanionRequestError)) return { message: generalFailure }
  switch (error.kind) {
    case 'network':
      return { message: `Conveyor did not get an answer, so ${uncertainOutcome[kind]}`, uncertain: true }
    case 'name_conflict':
      return {
        fields: {
          name: 'Another connection in this workspace has this name. Revoked connections keep their names. Choose another name.',
        },
      }
    case 'revoked':
      return { message: 'This connection is revoked, so you cannot change it. The list shows its current state.' }
    case 'not_found':
      return { message: 'Conveyor cannot find this connection. The list shows the current connections.' }
    case 'validation': {
      const form = kind === 'create' || kind === 'edit'
      const fields: Record<string, string> = {}
      const messages: string[] = []
      for (const { field } of error.fields) {
        if (error.signingKeyMissing && (field === 'webhook_url' || field === 'webhook_secret')) {
          if (form && field === 'webhook_url') fields.webhook_url = signingKeyMissingOnSave
          else messages.push(signingKeyMissingOnRotate)
        } else if (form && fieldExplanations[field]) {
          fields[field] = fieldExplanations[field]
        } else if (!form && field === 'webhook_url') {
          messages.push('This connection has no webhook address, so it has no signing secret to rotate.')
        } else {
          messages.push(requestRefused)
        }
      }
      if (messages.length === 0 && Object.keys(fields).length === 0) messages.push(requestRefused)
      return { fields, message: messages.length > 0 ? [...new Set(messages)].join(' ') : undefined }
    }
    default:
      return { message: generalFailure }
  }
}

// The fields of an edit that differ from the record the dialog opened with.
// An unchanged field is omitted, so the server keeps it.
export function updateOf(base: CompanionConnection, draft: ConnectionDraft): CompanionUpdateInput {
  const update: CompanionUpdateInput = {}
  // An untouched name is never sent, so a name that the server stored with
  // characters the client trims differently stays as it is.
  if (draft.name !== base.name) {
    const name = trimCompanionName(draft.name)
    if (name !== base.name) update.name = name
  }
  const sameSet = (left: string[], right: string[]) =>
    left.length === right.length && left.every((value) => right.includes(value))
  if (!sameSet(draft.capabilities, base.capabilities)) update.capabilities = draft.capabilities
  if (!sameSet(draft.allowed_stages, base.allowed_stages)) update.allowed_stages = draft.allowed_stages
  if (!sameSet(draft.subscribed_event_types, base.subscribed_event_types))
    update.subscribed_event_types = draft.subscribed_event_types
  const url = draft.webhook_url.trim()
  if (url === '' && base.webhook_url !== null) update.webhook_url = null
  if (url !== '' && url !== base.webhook_url) update.webhook_url = url
  if (draft.owner_user_id !== '' && draft.owner_user_id !== base.owner_user_id)
    update.owner_user_id = draft.owner_user_id
  return update
}

export function createOf(draft: ConnectionDraft): CompanionCreateInput {
  const url = draft.webhook_url.trim()
  return {
    name: trimCompanionName(draft.name),
    capabilities: draft.capabilities,
    allowed_stages: draft.allowed_stages,
    subscribed_event_types: draft.subscribed_event_types,
    webhook_url: url === '' ? null : url,
  }
}

export function useCompanionsController({ workspace, canManage }: { workspace: string; canManage: boolean }) {
  const queryClient = useQueryClient()
  // Set when the server refuses the caller (HTTP 401, or the concealed
  // workspace answer). The card stays hidden until the identity read takes
  // the capability away, or the workspace changes.
  const [refused, setRefused] = useState(false)
  const allowed = canManage && !refused && Boolean(workspace)
  const [dialog, setDialog] = useState<DialogState | null>(null)
  const [secret, setSecret] = useState<SecretState | null>(null)
  // Every act records the generation it started in. A capability loss, a
  // workspace change, or a dismissal starts a new generation, so a late answer
  // from an older one changes nothing and opens no dialog.
  const generation = useRef(0)
  const workspaceRef = useRef(workspace)
  workspaceRef.current = workspace

  const list = useQuery({
    queryKey: companionsQueryKey(workspace),
    queryFn: ({ signal }) => fetchCompanions(workspace, signal),
    enabled: allowed,
    retry: false,
  })
  const agents = useQuery({
    queryKey: companionAgentsQueryKey(workspace),
    queryFn: ({ signal }) => fetchCompanionAgents(workspace, signal),
    enabled: allowed,
    retry: false,
  })

  const refuse = useCallback(() => {
    generation.current++
    setRefused(true)
    setDialog(null)
    void queryClient.invalidateQueries({ queryKey: callerIdentityQueryOptions(workspaceRef.current).queryKey })
  }, [queryClient])

  // A lost capability, including a failed identity read, ends every act and
  // discards every ordinary draft. A secret already shown stays until the
  // operator dismisses it.
  useEffect(() => {
    if (canManage) return
    generation.current++
    setDialog(null)
    setRefused(false)
  }, [canManage])

  // A workspace change starts over. The route blocker asks first when a
  // secret is shown, so this drops only a secret of another workspace.
  useEffect(() => {
    generation.current++
    setDialog(null)
    setRefused(false)
    setSecret((current) => (current && current.workspace !== workspace ? null : current))
  }, [workspace])

  // A read that the server refuses for authorization applies the same rule
  // as an act that it refuses. Each refusal applies once: a query that is
  // enabled again keeps its old error until its new read settles, and that
  // old error must not hide the card again.
  const handledRefusals = useRef(new WeakSet<object>())
  useEffect(() => {
    // Every refusal is marked, also one that arrives while the card is
    // hidden, so no cached refusal of an earlier read hides it later.
    let fresh = false
    for (const error of [list.error, agents.error]) {
      if (!(error instanceof CompanionRequestError) || error.kind !== 'authorization') continue
      if (handledRefusals.current.has(error)) continue
      handledRefusals.current.add(error)
      fresh = fresh || allowed
    }
    if (fresh) refuse()
  }, [list.error, agents.error, allowed, refuse])

  const refresh = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: companionsQueryKey(workspaceRef.current) })
    void queryClient.invalidateQueries({ queryKey: companionAgentsQueryKey(workspaceRef.current) })
  }, [queryClient])

  // Only the sanitized record enters the cache.
  const store = useCallback(
    (connection: CompanionConnection) => {
      queryClient.setQueryData<CompanionConnection[]>(companionsQueryKey(workspaceRef.current), (current) => {
        if (!current) return current
        const index = current.findIndex((entry) => entry.id === connection.id)
        if (index < 0) return [...current, connection]
        return current.map((entry) => (entry.id === connection.id ? connection : entry))
      })
    },
    [queryClient],
  )

  const open = (next: ActDialogState) => {
    if (!allowed || secret) return
    setDialog(next)
  }

  const run = async (
    state: ActDialogState,
    act: () => Promise<CompanionIssued>,
    origin: SecretOrigin | null,
    name: string,
    minted: MintedValues,
  ) => {
    if (!allowed || secret) return
    const started = generation.current
    const startedIn = workspaceRef.current
    const current = () => generation.current === started && workspaceRef.current === startedIn
    setDialog({ ...state, busy: true, failure: null, wait: false })
    let issued: CompanionIssued
    try {
      issued = await act()
    } catch (error) {
      if (!current()) return
      if (error instanceof CompanionRequestError && error.kind === 'authorization') {
        refuse()
        return
      }
      // A success answer that the card cannot read: the change was made.
      // The card reads the list and the roster again, shows fixed text in
      // place of the act, and keeps no draft. It never sends the act again
      // and never stores a record or a value from this answer.
      if (error instanceof CompanionRequestError && error.kind === 'unreadable') {
        refresh()
        setDialog({ kind: 'result', minted })
        return
      }
      setDialog({ ...state, busy: false, wait: false, failure: failureFor(state.kind, error) })
      if (
        error instanceof CompanionRequestError &&
        (error.kind === 'network' || error.kind === 'revoked' || error.kind === 'not_found')
      )
        refresh()
      return
    }
    // A late answer after a capability loss, a refusal, or a workspace change
    // is dropped with any secret it carries.
    if (!current()) return
    store(issued.companion)
    refresh()
    setDialog(null)
    const values: CompanionSecrets = {}
    if (issued.secrets.bearer_token) values.bearer_token = issued.secrets.bearer_token
    if (issued.secrets.webhook_secret) values.webhook_secret = issued.secrets.webhook_secret
    if (origin && (values.bearer_token || values.webhook_secret))
      setSecret({ workspace: startedIn, origin, name: issued.companion.name || name, values })
  }

  const connections = list.data ?? []
  const byID = (id: string) => connections.find((entry) => entry.id === id)

  return {
    workspace,
    allowed,
    list,
    agents,
    connections,
    dialog,
    secret,
    byID,
    refresh,
    setDialog,
    openCreate: () => open({ kind: 'create', draft: emptyDraft(), busy: false, failure: null, wait: false }),
    openEdit: (connection: CompanionConnection) =>
      open({
        kind: 'edit',
        id: connection.id,
        base: connection,
        draft: draftOf(connection),
        busy: false,
        failure: null,
        wait: false,
      }),
    openConfirm: (kind: ConfirmKind, connection: CompanionConnection) =>
      open({ kind, id: connection.id, name: connection.name, busy: false, failure: null, wait: false }),
    // Closes the open dialog. A dialog that waits for an answer stays open
    // and says why.
    close: () => {
      setDialog((current) => (current && current.kind !== 'result' && current.busy ? { ...current, wait: true } : null))
    },
    // The values each act mints are known before the request, from the
    // submitted input and the record the dialog opened with.
    submit: (state: ActDialogState, payload?: CompanionCreateInput | CompanionUpdateInput) => {
      const ws = workspaceRef.current
      switch (state.kind) {
        case 'create': {
          const input = payload as CompanionCreateInput
          return run(
            state,
            () => createCompanion(ws, input),
            'create',
            input.name,
            input.webhook_url ? 'both' : 'token',
          )
        }
        case 'edit': {
          const input = payload as CompanionUpdateInput
          // A record with no address plus a new address is the first address.
          const firstWebhookAddress =
            state.base.webhook_url === null && typeof input.webhook_url === 'string' && input.webhook_url !== ''
          return run(
            state,
            () => updateCompanion(ws, state.id, input, { firstWebhookAddress }),
            'edit',
            state.base.name,
            firstWebhookAddress ? 'webhook' : 'none',
          )
        }
        case 'rotate-token':
          return run(state, () => rotateCompanionToken(ws, state.id), 'token', state.name, 'token')
        case 'rotate-webhook':
          return run(state, () => rotateCompanionWebhookSecret(ws, state.id), 'webhook', state.name, 'webhook')
        case 'revoke':
          return run(
            state,
            async () => ({ companion: await revokeCompanion(ws, state.id), secrets: {} }),
            null,
            state.name,
            'none',
          )
      }
    },
    // Explicit dismissal: the values are erased and never shown again.
    dismissSecret: () => {
      generation.current++
      setSecret(null)
    },
  }
}

function deliverySummary(connection: CompanionConnection) {
  if (!connection.webhook_configured) return 'No webhook'
  if (!connection.last_delivery_at) return 'No delivery yet'
  const status = connection.last_delivery_http_status
  const ok = status !== null && status >= 200 && status < 300 && !connection.last_delivery_error_class
  const what = ok
    ? `Delivered (HTTP ${status})`
    : `Failed${connection.last_delivery_error_class ? ` (${connection.last_delivery_error_class})` : ''}${status !== null ? `, HTTP ${status}` : ''}`
  return `${what} at ${formatTime(connection.last_delivery_at)}`
}

function formatTime(value: string) {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

function readWarning(error: unknown) {
  if (error instanceof CompanionRequestError && error.kind === 'network')
    return 'Conveyor did not get an answer, so the list can be out of date.'
  return 'Conveyor could not refresh the list. It shows the last list that it read.'
}

function Values({ label, values, empty }: { label: string; values: string[]; empty: string }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-faint">{label}</dt>
      <dd className="mt-0.5 flex min-w-0 flex-wrap gap-1">
        {values.length === 0 ? (
          <span className="text-sm text-muted">{empty}</span>
        ) : (
          values.map((value) => (
            <Badge key={value} variant="mono" className="max-w-full truncate font-mono">
              {value}
            </Badge>
          ))
        )}
      </dd>
    </div>
  )
}

function ConnectionRow({
  connection,
  roster,
  rosterFailed,
  controller,
}: {
  connection: CompanionConnection
  roster: CompanionAgent[]
  rosterFailed: boolean
  controller: CompanionsController
}) {
  const revoked = connection.status === 'revoked'
  return (
    <li data-companion={connection.id} className="min-w-0 space-y-3 py-3 first:pt-0 last:pb-0">
      <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <p className="break-words text-sm font-medium text-foreground">{connection.name}</p>
          <p className="break-words text-xs text-muted">
            Owner: {connection.owner_display_name || connection.owner_user_id}
          </p>
        </div>
        <Badge variant={revoked ? 'failure' : 'positive'} data-companion-status={connection.status}>
          {revoked ? 'Revoked' : 'Active'}
        </Badge>
      </div>
      <dl className="grid min-w-0 gap-3 sm:grid-cols-2">
        <Values label="Capabilities" values={connection.capabilities} empty="None" />
        <Values label="Stages it can claim" values={connection.allowed_stages} empty="None" />
        <div className="min-w-0">
          <dt className="text-xs text-faint">Webhook</dt>
          <dd className="mt-0.5 min-w-0 break-all text-sm text-muted" data-companion-webhook>
            {connection.webhook_configured && connection.webhook_url ? connection.webhook_url : 'Not set'}
          </dd>
        </div>
        <div className="min-w-0">
          <dt className="text-xs text-faint">Last delivery</dt>
          <dd className="mt-0.5 break-words text-sm text-muted" data-companion-delivery>
            {deliverySummary(connection)}
          </dd>
        </div>
        <Values label="Events" values={connection.subscribed_event_types} empty="None" />
        <div className="min-w-0">
          <dt className="text-xs text-faint">Agents</dt>
          <dd className="mt-0.5 flex min-w-0 flex-wrap gap-1" data-companion-agents>
            {revoked ? (
              <span className="text-sm text-muted">None, the connection is revoked</span>
            ) : roster.length > 0 ? (
              roster.map((agent) => (
                <Badge
                  key={agent.handle}
                  variant="outline"
                  className="max-w-full truncate font-mono"
                  title={agent.display_name}
                >
                  @{agent.handle}
                </Badge>
              ))
            ) : rosterFailed ? (
              <span className="text-sm text-muted">Not known, the roster read failed</span>
            ) : (
              <span className="text-sm text-muted">None registered</span>
            )}
          </dd>
        </div>
      </dl>
      {revoked ? (
        <p className="text-xs text-muted">
          Revoked{connection.revoked_at ? ` at ${formatTime(connection.revoked_at)}` : ''}. Its token does not work.
        </p>
      ) : (
        <div className="flex flex-wrap gap-2">
          <Button
            size="sm"
            variant="secondary"
            aria-label={`Edit ${connection.name}`}
            onClick={() => controller.openEdit(connection)}
          >
            Edit
          </Button>
          <Button
            size="sm"
            variant="secondary"
            aria-label={`Rotate token of ${connection.name}`}
            onClick={() => controller.openConfirm('rotate-token', connection)}
          >
            Rotate token
          </Button>
          <Button
            size="sm"
            variant="secondary"
            disabled={!connection.webhook_configured}
            aria-label={`Rotate webhook secret of ${connection.name}`}
            onClick={() => controller.openConfirm('rotate-webhook', connection)}
          >
            Rotate webhook secret
          </Button>
          <Button
            size="sm"
            variant="destructive"
            aria-label={`Revoke ${connection.name}`}
            onClick={() => controller.openConfirm('revoke', connection)}
          >
            Revoke
          </Button>
        </div>
      )}
    </li>
  )
}

// The list of the workspace's connections, for a caller that holds
// manage_workspace. The page mounts it only for such a caller.
export function CompanionsCard({ controller }: { controller: CompanionsController }) {
  const { list, agents } = controller
  const rosterFailed = agents.isError
  const rosters = useMemo(() => {
    const grouped = new Map<string, CompanionAgent[]>()
    for (const agent of agents.data ?? []) {
      grouped.set(agent.companion_id, [...(grouped.get(agent.companion_id) ?? []), agent])
    }
    return grouped
  }, [agents.data])
  if (!controller.allowed) return null
  const rosterOf = (connection: CompanionConnection) =>
    // The last roster read that succeeded stays in use after a failed
    // refresh. The roster in the list record serves only until one succeeds.
    agents.data ? (rosters.get(connection.id) ?? []) : connection.agents
  const busy = list.isFetching || agents.isFetching
  return (
    <Card data-companions-card>
      <CardHeader className="flex-wrap">
        <div className="min-w-0">
          <CardTitle className="flex items-center gap-2">
            <Link2 className="size-4 text-faint" />
            Companions
          </CardTitle>
          <p className="mt-1 text-xs text-muted">
            A companion connection lets an outside agent runtime work in this workspace with its own token.
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <Button
            size="sm"
            variant="ghost"
            disabled={busy}
            onClick={controller.refresh}
            aria-label="Refresh companion connections"
          >
            <RefreshCw />
            Refresh
          </Button>
          <Button size="sm" disabled={list.isPending} onClick={controller.openCreate}>
            <Plus />
            Add connection
          </Button>
        </div>
      </CardHeader>
      <CardContent className="space-y-3">
        {list.isPending ? (
          <p className="text-sm text-muted" role="status">
            Conveyor is reading the companion connections.
          </p>
        ) : list.isError && !list.data ? (
          <div role="alert" className="space-y-2 rounded-md border border-failure/30 bg-failure-soft p-3 text-sm">
            <p className="text-failure">Conveyor could not read the companion connections.</p>
            <Button size="sm" variant="secondary" onClick={controller.refresh}>
              Try again
            </Button>
          </div>
        ) : (
          <>
            {list.isError && (
              <p
                role="alert"
                className="rounded-md border border-attention/30 bg-attention-soft p-2 text-xs text-attention"
              >
                {readWarning(list.error)}
              </p>
            )}
            {rosterFailed && (
              <p
                role="alert"
                data-roster-warning
                className="rounded-md border border-attention/30 bg-attention-soft p-2 text-xs text-attention"
              >
                Conveyor could not read the agent roster. The agents shown can be out of date.
              </p>
            )}
            {controller.connections.length === 0 ? (
              <p className="text-sm text-muted" data-companions-empty>
                This workspace has no companion connections.
              </p>
            ) : (
              <ul className="divide-y divide-border">
                {controller.connections.map((connection) => (
                  <ConnectionRow
                    key={connection.id}
                    connection={connection}
                    roster={rosterOf(connection)}
                    rosterFailed={rosterFailed && !agents.data}
                    controller={controller}
                  />
                ))}
              </ul>
            )}
          </>
        )}
      </CardContent>
    </Card>
  )
}
