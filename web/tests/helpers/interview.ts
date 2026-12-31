import type { Page } from '@playwright/test'
import type { DecisionMode } from '../../src/lib/api'
import type {
  InterviewBuildDecision,
  InterviewBuildInput,
  InterviewBuildPermission,
  InterviewBuildResult,
  InterviewBuildReview,
  InterviewDecision,
  InterviewRecord,
  InterviewState,
} from '../../src/lib/types'
import { callerIdentity } from './caller-identity'

export const at = '2026-12-30T09:00:00Z'

export const decision: InterviewDecision = {
  id: 'd-orders',
  statement: 'One database keeps every order.',
  rationale: 'Order reads grow first.',
  requirement_ids: ['r-order', 'r-pay'],
  storage_notes: 'Orders live behind a storage interface, and only migrations change them.',
  dependency_notes: 'One adapter holds the payment service.',
  kind: 'architecture',
  summary: 'One database keeps every order',
  alternatives_rejected: 'A file, which a restart erases.',
  effects: { cost: 'No money is spent.' },
  target_state: 'Orders are in the database.',
  transition_rules: 'New orders go to the database first.',
  rollback_plan: 'Restore the earlier version.',
}

/** A draft that an agent saved. Its IDs, order, and optional fields must survive every later save. */
export function agentState(changes: Partial<InterviewState> = {}): InterviewState {
  return {
    project_kind: 'existing',
    repository: 'bakery',
    existing_behavior: 'Customers read the menu. A daily email lists the orders.',
    preservation_notes: ['The daily email stays.'],
    questions: [
      {
        id: 'q-keep',
        topic: 'What must stay',
        text: 'What must stay as it is?',
        choices: [{ id: 'all', text: 'All of it' }],
        status: 'answered',
        answer: { choice_id: null, text: 'The daily email stays.' },
      },
      {
        id: 'q-guests',
        topic: 'Guests',
        text: 'Can a guest order?',
        choices: [{ id: 'yes', text: 'Yes' }],
        status: 'skipped',
        answer: null,
      },
      {
        id: 'q-change',
        topic: 'Order changes',
        text: 'Can a customer change an order after they pay?',
        choices: [
          { id: 'yes', text: 'Yes, until the evening before' },
          { id: 'no', text: 'No' },
        ],
        status: 'pending',
        answer: null,
      },
    ],
    current_question_id: 'q-change',
    requirements: [
      {
        id: 'r-order',
        parent_id: null,
        text: 'A customer can order bread ahead.',
        acceptance_criteria: [{ id: 'c-order', text: 'The customer sees the pickup day.' }],
      },
      {
        id: 'r-pay',
        parent_id: 'r-order',
        text: 'A customer pays for the order on the site.',
        acceptance_criteria: [{ id: 'c-pay', text: 'A failed payment creates no order.' }],
      },
    ],
    decisions: [decision],
    proposed_mode: { mode: 'auto', scope: 'crate' },
    ...changes,
  }
}

type Write = { method: string; path: string; body: unknown; proof?: string; authorization?: string }
type Answer = { status: number; body: unknown } | 'drop'

/** A fake server that keeps revisions and builds once, in the shapes of internal/httpapi/interviews.go. */
export class InterviewServer {
  readonly records = new Map<string, InterviewRecord>()
  readonly writes: Write[] = []
  readonly reads: string[] = []
  readonly built = new Map<string, InterviewBuildResult>()
  workspaces = [{ id: 'demo', name: 'Demo', config_version: 1, created_at: at }]
  repos = ['bakery']
  role = 'operator'
  capabilities?: string[]
  inherited: DecisionMode = 'ask'
  configVersion = 3
  /** Answers the next write in place of the fake server. `drop` runs it and loses the answer. */
  next?: Answer
  /** Holds each write until it settles. */
  hold?: Promise<void>
  failBuildReads = false

  add(id: string, state: InterviewState, revision = 1) {
    this.records.set(id, this.record(id, state, revision))
    return this
  }

  record(id: string, state: InterviewState, revision: number): InterviewRecord {
    return {
      id,
      workspace_id: 'demo',
      revision,
      created_at: at,
      updated_at: at,
      state,
      undecided_topics: state.questions
        .filter((item) => item.status === 'skipped')
        .map((item) => ({ topic: item.topic, question_id: item.id })),
    }
  }

  state(id: string) {
    return (this.records.get(id) as InterviewRecord).state
  }

  /** The states that the page sent, in order. */
  states() {
    return this.writes.flatMap((write) => {
      const body = write.body as { state?: InterviewState }
      return body?.state ? [body.state] : []
    })
  }

  review(id: string): InterviewBuildReview {
    const { state, revision } = this.records.get(id) as InterviewRecord
    const requirementId = (local: string) => `req-${local}`
    const permission = (item: InterviewDecision, mode: DecisionMode): InterviewBuildPermission =>
      mode === 'product_only' || (mode === 'auto' && item.kind !== 'architecture')
        ? { factory_can_decide: true, reason: '', question: '' }
        : {
            factory_can_decide: false,
            reason: `the ${mode} mode needs a person for this decision`,
            question: 'Is one database the right place for every order?',
          }
    const approvals = (mode: DecisionMode) =>
      mode === 'product_only'
        ? { plan_state: 'not_required' as const, merge_approval: false }
        : { plan_state: 'needed' as const, merge_approval: true }
    const mode = state.proposed_mode
    return {
      interview_id: id,
      workspace_id: 'demo',
      revision,
      review_digest: `digest-${revision}-${this.configVersion}`,
      config_version: this.configVersion,
      inherited_mode: this.inherited,
      proposed_mode: mode && {
        ...mode,
        crate_name: mode.scope === 'crate' ? (state.requirements[0]?.text ?? '') : '',
      },
      requirements: state.requirements.map((item) => ({
        ref: `ref-${item.id}-${revision}`,
        local_id: item.id,
        requirement_id: requirementId(item.id),
        parent_requirement_id: item.parent_id ? requirementId(item.parent_id) : '',
        title: item.text,
        content: `# ${item.text}`,
        statements: [
          {
            id: 'REQ-1',
            statement: item.text,
            acceptance_criteria: item.acceptance_criteria.map((check, index) => ({
              id: `AC-1.${index + 1}`,
              statement: check.text,
            })),
          },
        ],
      })),
      decisions: state.decisions.map(
        (item): InterviewBuildDecision => ({
          ref: `ref-${item.id}-${revision}`,
          local_id: item.id,
          author_kind: 'factory',
          kind: item.kind ?? 'standard',
          statement: item.statement,
          summary: item.summary ?? item.statement,
          context: item.rationale,
          alternatives_rejected: item.alternatives_rejected ?? '',
          target_state: item.target_state ?? '',
          transition_rules: item.transition_rules ?? '',
          rollback_plan: item.rollback_plan ?? '',
          requirement_ids: item.requirement_ids.map(requirementId),
          not_stated: item.effects?.data_access ? [] : ['effects.data_access'],
          inherited: permission(item, this.inherited),
          proposed: mode ? permission(item, mode.mode) : null,
        }),
      ),
      tasks: state.requirements
        .filter((item) => !item.parent_id)
        .map((item) => ({
          local_id: item.id,
          title: `Build: ${item.text}`,
          body: `Build the product behavior.\n\n${item.text}`,
          repository: state.repository,
          requirement_ids: [requirementId(item.id)],
          inherited: approvals(this.inherited),
          proposed: mode ? approvals(mode.mode) : null,
        })),
      problems: this.repos.includes(state.repository)
        ? []
        : [
            {
              local_id: '',
              message: state.repository
                ? `The repository "${state.repository}" is not in this workspace.`
                : 'The draft names no repository.',
            },
          ],
    }
  }

  private write(path: string, body: unknown): Exclude<Answer, 'drop'> {
    if (path === '/v1/workspaces') {
      const created = { ...(body as { id: string; name: string }), config_version: 1, created_at: at }
      this.workspaces = [...this.workspaces, created]
      return { status: 201, body: created }
    }
    const [, id = '', build] = /\/interviews(?:\/([^/]+)(\/build)?)?$/.exec(path) ?? []
    if (!id) {
      const created = this.record('int_new', (body as { state: InterviewState }).state, 1)
      this.records.set(created.id, created)
      return { status: 201, body: created }
    }
    const held = this.records.get(id) as InterviewRecord
    const built = this.built.get(id)
    if (build) {
      if (built) return { status: 200, body: { status: 'built', review: null, result: built } }
      const input = body as InterviewBuildInput
      if (input.review_digest !== this.review(id).review_digest) {
        return {
          status: 409,
          body: {
            error: 'interview_build_stale',
            message: 'The interview, its review, or the workspace changed after you read this review.',
          },
        }
      }
      this.build(id)
      return { status: 201, body: { status: 'built', review: null, result: this.built.get(id) } }
    }
    if (built) return { status: 409, body: { error: 'interview_built', message: 'This interview was already built.' } }
    const input = body as { expected_revision: number; state: InterviewState }
    if (input.expected_revision !== held.revision) {
      return {
        status: 409,
        body: { error: 'interview_conflict', message: 'Another client saved this interview first.' },
      }
    }
    const saved = this.record(id, input.state, held.revision + 1)
    this.records.set(id, saved)
    return { status: 200, body: saved }
  }

  build(id: string) {
    const { revision } = this.records.get(id) as InterviewRecord
    this.built.set(id, {
      interview_id: id,
      revision,
      requirements: [],
      decisions: [],
      effective_mode: 'ask',
      mode_source: 'workspace',
      crate_id: '',
      tasks: [],
      built_by: 'user:usr_operator',
      built_at: at,
    })
  }

  private read(path: string, query: URLSearchParams): Answer {
    const workspace = query.get('workspace_id') ?? 'demo'
    if (path === '/v1/workspaces') return { status: 200, body: this.workspaces }
    if (path === '/v1/workspace') {
      const repos = this.repos.map((name) => ({ name, url: `https://github.com/acme/${name}.git`, base: 'main' }))
      return { status: 200, body: { workspace, max_bounces: 3, database: 'memory', repos } }
    }
    if (path === '/v1/requirements') return { status: 200, body: this.requirements() }
    const requirement = /^\/v1\/requirements\/([^/]+)$/.exec(path)?.[1]
    if (requirement) {
      const item = this.requirements().find((candidate) => candidate.requirement.id === requirement)
      return item
        ? {
            status: 200,
            body: {
              ...item,
              pending_versions: [],
              serving_blueprints: [],
              planning_sessions: [],
              artifacts: [],
              migrated_seed: false,
            },
          }
        : { status: 404, body: {} }
    }
    if (path.endsWith('/events'))
      return { status: 200, body: { events: [], total: 0, limit: 50, offset: 0, snapshot_id: 0 } }
    const interview = /\/interviews(?:\/([^/]+)(\/build)?)?$/.exec(path)
    if (!interview) return { status: 200, body: [] }
    const [, id, build] = interview
    if (!id) {
      const limit = Number(query.get('limit'))
      const offset = Number(query.get('offset'))
      const items = [...this.records.values()].map(({ state, undecided_topics: _topics, ...item }) => ({
        ...item,
        project_kind: state.project_kind,
        repository: state.repository,
      }))
      return {
        status: 200,
        body: { items: items.slice(offset, offset + limit), total: items.length, limit, offset },
      }
    }
    const record = this.records.get(id)
    if (!record) return { status: 404, body: { error: 'interview_not_found', message: 'The interview was not found.' } }
    if (!build) return { status: 200, body: record }
    if (this.failBuildReads) return { status: 503, body: { message: 'The server is busy.' } }
    const built = this.built.get(id)
    return {
      status: 200,
      body: built
        ? { status: 'built', review: null, result: built }
        : { status: 'review', review: this.review(id), result: null },
    }
  }

  // One confirmed requirement for each draft requirement, once the Build ran.
  private requirements() {
    return [...this.built.keys()].flatMap((id) =>
      this.state(id).requirements.map((item) => ({
        requirement: {
          id: `req-${item.id}`,
          slug: item.id,
          title: item.text,
          current_version: 1,
          ...(item.parent_id ? { parent_id: `req-${item.parent_id}` } : {}),
          statement_high_water_mark: 1,
          archived: false,
          workspace: 'demo',
          created_at: at,
          updated_at: at,
        },
        current_version: {
          requirement_id: `req-${item.id}`,
          version: 1,
          content: `# ${item.text}`,
          statements: [{ id: 'REQ-1', statement: item.text }],
          origin: 'operator',
          format: 'legacy',
          confirmed: true,
          retired: false,
          workspace: 'demo',
          created_at: at,
        },
        pending_version_count: 0,
      })),
    )
  }

  async serve(page: Page) {
    await page.route('**/v1/**', async (route) => {
      const request = route.request()
      const url = new URL(request.url())
      if (url.pathname.endsWith('/stream')) return route.abort()
      if (url.pathname === '/v1/me') {
        return route.fulfill({
          json: callerIdentity(
            {
              id: 'usr_operator',
              display_name: 'Operator',
              role: this.role,
              capabilities: this.capabilities,
              can_create_workspaces: true,
            },
            request,
          ),
        })
      }
      if (request.method() === 'GET') {
        this.reads.push(url.pathname)
        const answer = this.read(url.pathname, url.searchParams)
        return answer === 'drop' ? route.abort() : route.fulfill({ status: answer.status, json: answer.body })
      }
      const body = request.postDataJSON()
      this.writes.push({
        method: request.method(),
        path: url.pathname,
        body,
        proof: request.headers()['x-conveyor-csrf'],
        authorization: request.headers().authorization,
      })
      await this.hold
      const planned = this.next
      this.next = undefined
      if (planned && planned !== 'drop') return route.fulfill({ status: planned.status, json: planned.body })
      const answer = this.write(url.pathname, body)
      return planned === 'drop' ? route.abort() : route.fulfill({ status: answer.status, json: answer.body })
    })
  }
}
