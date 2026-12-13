// Companion connection helpers for the Workspace page (component-companions
// v2, Public surfaces; req-companion-connections AC-5.1, AC-5.2;
// req-security-boundaries AC-2.9). The routes, records, and refusal codes are
// the ones docs/companions.md states. A helper reads only `error` from a
// refusal body, and `fields` for validation_failed; it never keeps the
// server's message. A one-time bearer token or webhook signing secret is
// returned to the caller apart from the sanitized record and never enters an
// error, a log, or a query cache. No helper logs a request or a response.

export const companionCapabilities = ['forum_participate', 'claim_work', 'request_changes'] as const
export const companionStages = ['plan', 'implement', 'verify', 'review', 'risk'] as const
export const companionEventTypes = [
  'forum.thread_created',
  'forum.comment_created',
  'work_order.claimable',
  'gate.resolved',
] as const

export type CompanionCapability = (typeof companionCapabilities)[number]
export type CompanionStage = (typeof companionStages)[number]
export type CompanionEventType = (typeof companionEventTypes)[number]

// The A record: one active agent a connection registers.
export interface CompanionAgent {
  companion_id: string
  companion_name: string
  handle: string
  display_name: string
  role_summary: string
  is_admin: boolean
}

// The C record. It holds no token, salt, hash, ciphertext, or secret.
export interface CompanionConnection {
  id: string
  workspace_id: string
  name: string
  status: 'active' | 'revoked'
  owner_user_id: string
  owner_display_name: string
  capabilities: string[]
  allowed_stages: string[]
  subscribed_event_types: string[]
  webhook_url: string | null
  webhook_configured: boolean
  last_delivery_http_status: number | null
  last_delivery_error_class: string | null
  last_delivery_at: string | null
  last_delivery_id: string | null
  revoked_at: string | null
  created_at: string
  updated_at: string
  agents: CompanionAgent[]
}

// The one-time values an answer carries. Only the act that minted them
// receives them, and only once.
export interface CompanionSecrets {
  bearer_token?: string
  webhook_secret?: string
}

export interface CompanionIssued {
  companion: CompanionConnection
  secrets: CompanionSecrets
}

export interface CompanionCreateInput {
  name: string
  capabilities: string[]
  allowed_stages: string[]
  subscribed_event_types: string[]
  webhook_url: string | null
}

// Omitted fields stay unchanged. webhook_url null removes the URL and its
// signing secret.
export type CompanionUpdateInput = Partial<CompanionCreateInput & { owner_user_id: string }>

export interface CompanionFieldRefusal {
  field: string
}

// How the card answers a failed request (approved plan, State-by-change
// table). `authorization` is HTTP 401, whatever the body, and 404
// workspace_not_found. `network` is a request with no answer, so its outcome
// is unknown. `unreadable` is a success status whose body the card cannot
// read: the server made the change, so it is not a refusal. `general` is an
// unknown code, another 5xx, or a refusal body the card cannot read.
export type CompanionFailureKind =
  | 'authorization'
  | 'validation'
  | 'name_conflict'
  | 'revoked'
  | 'not_found'
  | 'network'
  | 'unreadable'
  | 'general'

export class CompanionRequestError extends Error {
  readonly kind: CompanionFailureKind
  readonly status: number
  readonly code: string
  readonly fields: CompanionFieldRefusal[]
  readonly signingKeyMissing: boolean

  constructor(
    kind: CompanionFailureKind,
    status: number,
    code = '',
    fields: CompanionFieldRefusal[] = [],
    signingKeyMissing = false,
  ) {
    // The message is fixed per kind: it never repeats a body, a value, or a
    // server sentence.
    super(`companion request failed: ${kind}`)
    this.name = 'CompanionRequestError'
    this.kind = kind
    this.status = status
    this.code = code
    this.fields = fields
    this.signingKeyMissing = signingKeyMissing
  }
}

// The fixed explanation the server gives a refused webhook secret while the
// process key is not configured (internal/companions SigningKeyMessage). The
// card compares it and writes its own sentence; it shows no server text.
const signingKeyRefusal = 'webhook signing encryption is not configured'

export function companionsQueryKey(workspace: string) {
  return ['companions', workspace] as const
}

export function companionAgentsQueryKey(workspace: string) {
  return ['companion-agents', workspace] as const
}

function companionsPath(workspace: string, suffix = '') {
  return `/v1/workspaces/${encodeURIComponent(workspace)}/companions${suffix}`
}

function connectionPath(workspace: string, companionID: string, suffix = '') {
  return companionsPath(workspace, `/${encodeURIComponent(companionID)}${suffix}`)
}

const sessionHeaders = { 'Content-Type': 'application/json', 'X-Conveyor-CSRF': '1' }

async function send(url: string, init: RequestInit): Promise<unknown> {
  let response: Response
  try {
    response = await fetch(url, { ...init, headers: sessionHeaders })
  } catch (error) {
    if (error instanceof DOMException && error.name === 'AbortError') throw error
    throw new CompanionRequestError('network', 0)
  }
  // HTTP 401 is an authorization refusal whatever its body, so the status
  // decides before the body is read.
  if (response.status === 401) throw new CompanionRequestError('authorization', 401)
  let text: string
  try {
    text = await response.text()
  } catch {
    throw new CompanionRequestError('network', response.status)
  }
  if (!response.ok) throw refusal(response.status, text)
  try {
    return JSON.parse(text) as unknown
  } catch {
    throw unreadable(response.status)
  }
}

function refusal(status: number, text: string): CompanionRequestError {
  let body: unknown
  try {
    body = JSON.parse(text)
  } catch {
    return new CompanionRequestError('general', status)
  }
  const object = plainObject(body)
  const code = typeof object?.error === 'string' ? object.error : ''
  if (status === 404 && code === 'workspace_not_found') return new CompanionRequestError('authorization', status, code)
  if (status === 404 && code === 'companion_not_found') return new CompanionRequestError('not_found', status, code)
  if (status === 409 && code === 'name_conflict') return new CompanionRequestError('name_conflict', status, code)
  if (status === 409 && code === 'companion_revoked') return new CompanionRequestError('revoked', status, code)
  if (status === 422 && code === 'validation_failed') {
    const entries = Array.isArray(object?.fields) ? object.fields : []
    const fields: CompanionFieldRefusal[] = []
    let signingKeyMissing = false
    for (const entry of entries) {
      const field = plainObject(entry)
      if (typeof field?.field !== 'string') continue
      fields.push({ field: field.field })
      if (field.message === signingKeyRefusal) signingKeyMissing = true
    }
    return new CompanionRequestError('validation', status, code, fields, signingKeyMissing)
  }
  return new CompanionRequestError('general', status, code)
}

function plainObject(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : null
}

function isString(value: unknown): value is string {
  return typeof value === 'string'
}

function isStringArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every(isString)
}

function nullable<T>(value: unknown, check: (candidate: unknown) => candidate is T): value is T | null {
  return value === null || check(value)
}

function isInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value)
}

function readAgent(value: unknown): CompanionAgent | null {
  const object = plainObject(value)
  if (
    !object ||
    !isString(object.companion_id) ||
    !isString(object.companion_name) ||
    !isString(object.handle) ||
    !isString(object.display_name) ||
    !isString(object.role_summary) ||
    typeof object.is_admin !== 'boolean'
  )
    return null
  return {
    companion_id: object.companion_id,
    companion_name: object.companion_name,
    handle: object.handle,
    display_name: object.display_name,
    role_summary: object.role_summary,
    is_admin: object.is_admin,
  }
}

function readAgents(value: unknown): CompanionAgent[] | null {
  if (!Array.isArray(value)) return null
  const agents: CompanionAgent[] = []
  for (const entry of value) {
    const agent = readAgent(entry)
    if (!agent) return null
    agents.push(agent)
  }
  return agents
}

// Copies exactly the C fields into a new object, so no other member of an
// answer, such as a one-time secret, can reach a cache through the record.
function readConnection(value: unknown): CompanionConnection | null {
  const object = plainObject(value)
  if (!object) return null
  const agents = readAgents(object.agents)
  if (
    !agents ||
    !isString(object.id) ||
    !isString(object.workspace_id) ||
    !isString(object.name) ||
    (object.status !== 'active' && object.status !== 'revoked') ||
    !isString(object.owner_user_id) ||
    !isString(object.owner_display_name) ||
    !isStringArray(object.capabilities) ||
    !isStringArray(object.allowed_stages) ||
    !isStringArray(object.subscribed_event_types) ||
    !nullable(object.webhook_url, isString) ||
    typeof object.webhook_configured !== 'boolean' ||
    !nullable(object.last_delivery_http_status, isInteger) ||
    !nullable(object.last_delivery_error_class, isString) ||
    !nullable(object.last_delivery_at, isString) ||
    !nullable(object.last_delivery_id, isString) ||
    !nullable(object.revoked_at, isString) ||
    !isString(object.created_at) ||
    !isString(object.updated_at)
  )
    return null
  return {
    id: object.id,
    workspace_id: object.workspace_id,
    name: object.name,
    status: object.status,
    owner_user_id: object.owner_user_id,
    owner_display_name: object.owner_display_name,
    capabilities: [...object.capabilities],
    allowed_stages: [...object.allowed_stages],
    subscribed_event_types: [...object.subscribed_event_types],
    webhook_url: object.webhook_url,
    webhook_configured: object.webhook_configured,
    last_delivery_http_status: object.last_delivery_http_status,
    last_delivery_error_class: object.last_delivery_error_class,
    last_delivery_at: object.last_delivery_at,
    last_delivery_id: object.last_delivery_id,
    revoked_at: object.revoked_at,
    created_at: object.created_at,
    updated_at: object.updated_at,
    agents,
  }
}

// A success status with a body the card cannot read. For an act, the change
// was made and its answer is lost (req-companion-connections AC-1.1, AC-1.3).
// A list or roster read shows it as a failed read.
function unreadable(status = 200): CompanionRequestError {
  return new CompanionRequestError('unreadable', status)
}

// One answer of an act: the record, and only the secrets that answer is
// documented to carry. A secret that is expected and missing, or present and
// not a string, makes the answer unreadable.
function readIssued(body: unknown, expect: { bearer?: boolean; webhook?: 'always' | 'maybe' }): CompanionIssued {
  const object = plainObject(body)
  const companion = readConnection(object?.companion)
  if (!object || !companion) throw unreadable()
  const secrets: CompanionSecrets = {}
  if (expect.bearer) {
    if (!isString(object.bearer_token) || object.bearer_token === '') throw unreadable()
    secrets.bearer_token = object.bearer_token
  }
  if (expect.webhook === 'always' || (expect.webhook === 'maybe' && object.webhook_secret !== undefined)) {
    if (!isString(object.webhook_secret) || object.webhook_secret === '') throw unreadable()
    secrets.webhook_secret = object.webhook_secret
  }
  return { companion, secrets }
}

// GET /v1/workspaces/{id}/companions, the whole list: the card sends no page
// parameter.
export async function fetchCompanions(workspace: string, signal?: AbortSignal): Promise<CompanionConnection[]> {
  const body = plainObject(await send(companionsPath(workspace), { signal }))
  if (!body || !Array.isArray(body.companions)) throw unreadable()
  const connections: CompanionConnection[] = []
  for (const entry of body.companions) {
    const connection = readConnection(entry)
    if (!connection) throw unreadable()
    connections.push(connection)
  }
  return connections
}

// GET /v1/workspaces/{id}/companions/agents, every active agent of the
// workspace's active connections.
export async function fetchCompanionAgents(workspace: string, signal?: AbortSignal): Promise<CompanionAgent[]> {
  const body = plainObject(await send(companionsPath(workspace, '/agents'), { signal }))
  const agents = readAgents(body?.agents)
  if (!agents) throw unreadable()
  return agents
}

export async function createCompanion(workspace: string, input: CompanionCreateInput): Promise<CompanionIssued> {
  const body = await send(companionsPath(workspace), { method: 'POST', body: JSON.stringify(input) })
  return readIssued(body, { bearer: true, webhook: input.webhook_url ? 'always' : undefined })
}

export async function updateCompanion(
  workspace: string,
  companionID: string,
  input: CompanionUpdateInput,
  options: { firstWebhookAddress?: boolean } = {},
): Promise<CompanionIssued> {
  const body = await send(connectionPath(workspace, companionID), { method: 'PATCH', body: JSON.stringify(input) })
  // Only an update that sets the first URL returns a secret. The caller knows
  // from the record it edited whether the URL is the first one, so a missing
  // secret on that update makes the answer unreadable. A replaced URL keeps
  // its secret, and the answer can omit it.
  const webhook = options.firstWebhookAddress ? 'always' : typeof input.webhook_url === 'string' ? 'maybe' : undefined
  return readIssued(body, { webhook })
}

export async function rotateCompanionToken(workspace: string, companionID: string): Promise<CompanionIssued> {
  const body = await send(connectionPath(workspace, companionID, '/rotate-token'), { method: 'POST', body: '{}' })
  return readIssued(body, { bearer: true })
}

export async function rotateCompanionWebhookSecret(workspace: string, companionID: string): Promise<CompanionIssued> {
  const body = await send(connectionPath(workspace, companionID, '/rotate-webhook-secret'), {
    method: 'POST',
    body: '{}',
  })
  return readIssued(body, { webhook: 'always' })
}

export async function revokeCompanion(workspace: string, companionID: string): Promise<CompanionConnection> {
  const body = plainObject(
    await send(connectionPath(workspace, companionID, '/revoke'), { method: 'POST', body: '{}' }),
  )
  const companion = readConnection(body?.companion)
  if (!companion) throw unreadable()
  return companion
}

// One character is one Unicode code point (component-companions invariant 9),
// not one UTF-16 unit.
export function codePointLength(value: string) {
  return [...value].length
}

export const companionNameLimit = 120
export const companionWebhookURLLimit = 2048

// Trims surrounding white space as the server does (Go's strings.TrimSpace
// trims the Unicode White_Space characters). String.prototype.trim also
// removes U+FEFF, which the server keeps.
export function trimCompanionName(name: string) {
  return name.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '')
}

// The client checks of a draft name; the server checks again.
export function companionNameProblem(name: string): 'empty' | 'long' | null {
  const trimmed = trimCompanionName(name)
  if (trimmed === '') return 'empty'
  if (codePointLength(trimmed) > companionNameLimit) return 'long'
  return null
}

// The client checks of a draft webhook URL. An empty value means no URL.
export function companionWebhookURLProblem(value: string): 'long' | 'not_https' | 'user_info' | null {
  if (value === '') return null
  if (codePointLength(value) > companionWebhookURLLimit) return 'long'
  let url: URL
  try {
    url = new URL(value)
  } catch {
    return 'not_https'
  }
  if (url.protocol !== 'https:' || !url.hostname) return 'not_https'
  if (url.username || url.password) return 'user_info'
  return null
}
