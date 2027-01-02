import type { Page, Route } from '@playwright/test'
import type { ActivityItem, NextAction, NextActionChoice, WorkOrder } from '../../src/lib/types'
import { completeActivityFor } from './bounded-detail'

// A fake server for GET /v1/tasks/{id}/next-action in specs whose fixtures
// predate the next-action projection. It stands in for internal/nextaction:
// the kinds, labels, summaries and choices are the server catalogue's
// (catalogue.go, choices.go), chosen from the activity fixture the page was
// served. The dashboard itself never makes these decisions.

// Each choice carries the server's own effect sentence (choices.go), so a
// surface that prints an effect prints the server's words, not the label.
type ChoiceSpec = [id: string, label: string, method: string, path: string, effect: string]

const review: ChoiceSpec[] = [
  ['approve', 'Approve', 'POST', '/v1/tasks/{id}/review', 'Accepts the gate.'],
  ['redirect', 'Redirect', 'POST', '/v1/tasks/{id}/review', 'Sends the task back with guidance.'],
  ['reject', 'Reject', 'POST', '/v1/tasks/{id}/review', 'Closes the task.'],
]
export const startOverEffect =
  "Cancels this task and creates a new task with a new branch. Conveyor also tries to close this task's open pull request."
export const stalledRecoverEffect =
  'Puts this work order back in the queue. Keeps this task, its branch, and any existing pull request.'
export const parkedRecoverEffect = 'Puts this task back in the queue. Keeps its branch and any existing pull request.'
// A stall on a running task: the server refuses redispatch ("task is already
// active") and change_policy (no recovery refusal), so Recover and Start over
// are the choices it offers.
const stalledChoices: ChoiceSpec[] = [
  ['recover', 'Recover', 'POST', '/v1/work-orders/{order_id}/recover', stalledRecoverEffect],
  ['start_over', 'Start over', 'POST', '/v1/tasks/{id}/restart', startOverEffect],
]

const catalogue: Record<string, { label: string; summary: string; question?: string; choices: ChoiceSpec[] }> = {
  terminal: { label: 'Finished', summary: 'This task is finished.', choices: [] },
  parked: {
    label: 'Decide on a parked task',
    summary: 'This task is parked.',
    question: 'Put it back, or close it?',
    choices: [
      ['recover', 'Recover', 'POST', '/v1/tasks/{id}/redispatch', parkedRecoverEffect],
      ['close', 'Close', 'POST', '/v1/tasks/{id}/close', 'Closes the task.'],
      ['start_over', 'Start over', 'POST', '/v1/tasks/{id}/restart', startOverEffect],
    ],
  },
  plan_approval: {
    label: 'Plan approval',
    summary: 'The execution plan is waiting for approval.',
    question: 'Approve this plan?',
    choices: review,
  },
  plan_revision: {
    label: 'Plan revision',
    summary: 'Implementation asked to revise the plan.',
    question: 'Accept the revised plan?',
    choices: [
      ['approve_revision', 'Approve revision', 'POST', '/v1/tasks/{id}/review', 'Accepts the revised plan.'],
      ['decline', 'Decline', 'POST', '/v1/tasks/{id}/review', 'Sends the revision back with direction.'],
      ['reject', 'Reject', 'POST', '/v1/tasks/{id}/review', 'Closes the task.'],
    ],
  },
  merge_approval: {
    label: 'Merge approval',
    summary: 'The reviewed branch is waiting for merge approval.',
    question: 'Approve the merge?',
    choices: [
      ['approve', 'Approve', 'POST', '/v1/tasks/{id}/review', 'Approves the merge.'],
      ['request_changes', 'Request changes', 'POST', '/v1/tasks/{id}/request-changes', 'Sends the branch back.'],
    ],
  },
  review_bounce_limit: {
    label: 'Review bounce limit',
    summary: 'Review bounced until the limit.',
    question: 'Recover this review?',
    choices: review,
  },
  job_failure: { label: 'Job failure', summary: 'A job failed and needs a person.', choices: review },
  merge_conflict: {
    label: 'Merge conflict',
    summary: 'Automatic conflict fixes are exhausted.',
    choices: [
      [
        'fix_merge_conflict',
        'Fix merge conflict',
        'POST',
        '/v1/tasks/{id}/merge-conflict-fix',
        'Dispatches a conflict-fix order.',
      ],
    ],
  },
  check_hold: {
    label: 'Checks hold the merge',
    summary: 'A failed check holds the merge of the approved head.',
    question: 'Rerun the failed check on GitHub, merge the approved head anyway, request changes, or close?',
    choices: [
      ['merge', 'Merge', 'POST', '/v1/tasks/{id}/merge', 'Merges the approved head.'],
      ['request_changes', 'Request changes…', 'POST', '/v1/tasks/{id}/request-changes', 'Sends the branch back.'],
      ['close', 'Close…', 'POST', '/v1/tasks/{id}/close', 'Closes the task.'],
    ],
  },
  merge_execution: {
    label: 'Merge',
    summary: 'The merge gate is on and the branch is ready to merge.',
    question: 'Merge this branch?',
    choices: [
      ['merge', 'Merge', 'POST', '/v1/tasks/{id}/merge', 'Merges the approved head.'],
      ['request_changes', 'Request changes', 'POST', '/v1/tasks/{id}/request-changes', 'Sends the branch back.'],
      ['close', 'Close', 'POST', '/v1/tasks/{id}/close', 'Closes the task.'],
    ],
  },
  merging: { label: 'Merging', summary: 'Conveyor is merging this branch.', choices: [] },
  agent_question: {
    label: 'Agent question',
    summary: 'The agent stopped for a decision.',
    question: 'Answer the agent?',
    choices: [],
  },
  // The two authority-conflict variants of catalogue.go (NA-4), selected by
  // whether any cited document has a pending proposal.
  'agent_question:cited_revisions': {
    label: 'Cited revisions need a decision',
    summary:
      'The agent asks you to confirm or dismiss proposed revisions to cited documents, then recover the order with direction.',
    question: 'Will you confirm or dismiss the cited revisions, then recover the order with direction?',
    choices: [],
  },
  'agent_question:revision_needed': {
    label: 'Cited documents need a revision',
    summary: 'The agent asks you to author a revision of the cited documents, then recover the order with direction.',
    question: 'Will you author a revision of the cited documents, then recover the order with direction?',
    choices: [],
  },
  verification_disposition: {
    label: 'Verification disposition',
    summary: 'Verification needs a disposition.',
    question: 'Was the change applied?',
    choices: [],
  },
  dependency_unsatisfiable: {
    label: 'Dependency unsatisfiable',
    summary: 'A dependency ended without merging.',
    question: 'Remove the dependency, or close the task?',
    choices: [],
  },
  stalled: { label: 'Stalled', summary: 'This order cannot be claimed.', choices: stalledChoices },
  // The stall reasons of catalogue.go the fixtures reach. The reason code
  // stays in details.stall_reason.
  'stalled:retry_suppressed': {
    label: 'Needs recovery',
    summary: 'No one can claim this order yet. Conveyor waits before it recovers a plain release.',
    choices: stalledChoices,
  },
  'stalled:timed_out': { label: 'Timed out', summary: 'The execution deadline passed.', choices: stalledChoices },
  blocked: { label: 'Blocked', summary: 'This task is waiting on another task.', choices: [] },
  // The factory's own working row, and an agent's when its stage is unknown.
  working: { label: 'Working', summary: 'An agent is working on this task.', choices: [] },
  retrying: { label: 'Retrying', summary: 'Conveyor will retry this automatically.', choices: [] },
}

const workingByStage: Record<string, string> = {
  spec: 'An agent is planning this task.',
  implement: 'An agent is implementing this task.',
  review: 'An agent is reviewing this task.',
  verify: 'An agent is verifying this task.',
}

const operatorKinds: Record<string, true> = {
  parked: true,
  plan_approval: true,
  plan_revision: true,
  merge_approval: true,
  review_bounce_limit: true,
  job_failure: true,
  merge_conflict: true,
  merge_execution: true,
  check_hold: true,
  agent_question: true,
  verification_disposition: true,
  dependency_unsatisfiable: true,
  stalled: true,
}

function activityTime(order: WorkOrder) {
  return new Date(
    order.updated_at ?? order.last_failure_at ?? order.execution_started_at ?? order.queue_entered_at,
  ).getTime()
}

// The order the server would name as current, and the kind it would state.
function orderKind(item: ActivityItem): { kind: string; order?: WorkOrder } | undefined {
  const orders = item.work_orders ?? []
  const newestPerStage = new Map<string, WorkOrder>()
  for (const order of orders) {
    if (order.state === 'cancelled') continue
    const seen = newestPerStage.get(order.stage)
    if (!seen || (order.created_at ?? '') > (seen.created_at ?? '')) newestPerStage.set(order.stage, order)
  }
  const candidates = orders
    .filter((order) => !(order.stage === 'review' && (order.review_round ?? 0) > 0))
    .filter((order) => order.state === 'claimed' || ['queued', 'stale', 'timed_out'].includes(order.state))
    .filter((order) => order.state === 'claimed' || newestPerStage.get(order.stage)?.id === order.id)
    .sort((a, b) => activityTime(b) - activityTime(a))
  const claimed = candidates.find((order) => order.state === 'claimed')
  if (claimed) return { kind: 'working', order: claimed }
  const blockingIDs = item.task.blocking_task_ids ?? []
  const unsatisfiable = orders.find(
    (order) =>
      order.stage === 'implement' &&
      order.state === 'queued' &&
      !order.claimable &&
      blockingIDs.length > 0 &&
      (item.stalled?.unsatisfiable_edge === true || (order.unsatisfiable_task_ids?.length ?? 0) > 0),
  )
  const paused = candidates.find(
    (order) =>
      order.state !== 'queued' || Boolean(order.last_attempt_outcome || order.retry_suppressed || order.next_retry_at),
  )
  if (!paused) {
    if (unsatisfiable) return { kind: 'dependency_unsatisfiable', order: unsatisfiable }
    const waiting = orders.find(
      (order) => order.stage === 'implement' && order.state === 'queued' && !order.claimable && blockingIDs.length > 0,
    )
    if (waiting) return { kind: 'blocked', order: waiting }
    return undefined
  }
  if (paused.next_retry_at && !paused.retry_suppressed) return { kind: 'retrying', order: paused }
  // Row 9 takes a checkpoint only with its decision request (project.go); a
  // checkpoint without one is a retry-suppressed stall.
  if (paused.last_failure_message === 'operator checkpoint reached' && paused.checkpoint?.decision_request?.trim())
    return { kind: 'agent_question', order: paused }
  if (paused.stage === 'verify' && paused.checkpoint?.verification)
    return { kind: 'verification_disposition', order: paused }
  return { kind: 'stalled', order: paused }
}

function gateKind(item: ActivityItem): string {
  // A failed triage holds the task without a gate kind: the server's job_failure.
  if (item.task.recovery_stage === 'triage') return 'job_failure'
  const events = item.events ?? []
  for (let i = events.length - 1; i >= 0; i--) {
    const kind = events[i].kind
    if (kind.startsWith('intervention.')) break
    if (kind === 'work_order.plan_revision_requested') return 'plan_revision'
  }
  if (item.at_merge_gate) return 'merge_approval'
  for (let i = events.length - 1; i >= 0; i--) {
    const kind = events[i].kind
    if (kind === 'pipeline.bounce_limit') return 'review_bounce_limit'
    if (kind === 'job.timeout') return 'job_failure'
    if (kind === 'job.created' || kind.startsWith('intervention.')) break
  }
  return 'plan_approval'
}

export function projectNextAction(item: ActivityItem): NextAction {
  // A fixture that carries the server's full statement, choices included, is
  // served as given; this stand-in projects only the shapes older fixtures need.
  if (item.next_action && 'choices' in item.next_action) return item.next_action as NextAction
  const task = item.task
  let kind: string
  let order: WorkOrder | undefined
  if (task.state === 'merged' || task.state === 'closed') kind = 'terminal'
  else if (task.state === 'parked') kind = 'parked'
  else if (task.state === 'awaiting_human') kind = gateKind(item)
  else if (task.state === 'approved') kind = task.merge_approval ? 'merge_execution' : 'merging'
  else {
    const current = orderKind(item)
    kind = current?.kind ?? 'working'
    order = current?.order
  }
  // The agent-question details the server copies from the selected order's
  // checkpoint (project.go): the decision request, class, and the pending
  // versions of cited documents, one per document and version.
  const checkpoint = kind === 'agent_question' ? order?.checkpoint : undefined
  const details: NextAction['details'] = {}
  let variant = kind
  if (checkpoint?.decision_request) {
    details.checkpoint = checkpoint.decision_request
    if (checkpoint.class === 'authority_conflict') {
      const proposals = new Map<string, { tier: string; id: string; version: number }>()
      for (const citation of checkpoint.citations ?? []) {
        for (const proposal of citation.pending_proposals ?? []) {
          const version = proposal.version ?? 0
          proposals.set(`${citation.document_id}:${version}`, {
            tier: citation.document_kind,
            id: citation.document_id,
            version,
          })
        }
      }
      details.pending_proposals = [...proposals.values()]
      variant = proposals.size > 0 ? 'agent_question:cited_revisions' : 'agent_question:revision_needed'
    }
  }
  if (kind === 'stalled' && order) {
    // stall.go's precedence: retry suppression before a timed-out state.
    const reason = order.retry_suppressed ? 'retry_suppressed' : order.state === 'timed_out' ? 'timed_out' : ''
    if (reason) {
      details.stall_reason = reason
      variant = `stalled:${reason}`
    }
  }
  const entry = catalogue[variant]
  const agentWorking = kind === 'working' && order?.state === 'claimed'
  const summary = (agentWorking && order && workingByStage[order.stage]) || entry.summary
  const choices: NextActionChoice[] = entry.choices.map(([id, label, method, path, effect]) => ({
    id,
    label,
    effect,
    method,
    path: path.replace('{id}', task.id).replace('{order_id}', order?.id ?? ''),
    capability: '',
    allowed: true,
  }))
  return {
    kind,
    label: entry.label,
    actor: operatorKinds[kind]
      ? 'operator'
      : kind === 'terminal'
        ? 'none'
        : kind === 'blocked'
          ? 'dependency'
          : agentWorking
            ? 'agent'
            : 'factory',
    judgment: operatorKinds[kind] === true,
    summary,
    question: entry.question,
    deadline: null,
    choices,
    current_order: order && {
      id: order.id,
      stage: order.stage,
      state: order.state,
      queue_deadline: null,
      execution_deadline: null,
      lease_expires_at: null,
    },
    details,
  }
}

function withCompact(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(withCompact)
  const item = value as ActivityItem | null
  if (!item || typeof item !== 'object' || !item.task || item.next_action || !Array.isArray(item.events)) return value
  const { label, actor, kind, judgment, summary, deadline } = projectNextAction(item)
  return { ...item, next_action: { label, actor, kind, judgment, summary, deadline } }
}

const nextActionURL = /\/v1\/tasks\/[^/]+\/next-action(\?|$)/

// Serves each task's next action from the newest activity body the page
// received for it, so per-test activity overrides drive the projection too,
// and adds the compact next action the server puts on every activity item.
// Install it before any other route: it wraps later `page.route` handlers so
// their activity bodies carry the projection and they never answer the
// next-action read themselves. Activity reads still in flight are awaited, so
// a refetch after an act sees the refreshed fixture.
export async function serveNextActionsFromActivity(page: Page) {
  const latest = new Map<string, ActivityItem>()
  const pending = new Map<string, Set<Promise<unknown>>>()
  const taskOf = (url: string) => new URL(url).pathname.match(/^\/v1\/tasks\/([^/]+)\/activity$/)?.[1]
  // A page load replaces the document, and the reload can cancel a read of
  // the old document so that its response never settles. That read can never
  // answer the new page, so a next-action read of the new page must not wait
  // for it. A main-frame navigation request marks a page load, and the commit
  // of that load drops every read still pending from the old document. A
  // same-document navigation sends no navigation request and drops nothing.
  let loading = false
  page.on('framenavigated', (frame) => {
    if (frame !== page.mainFrame() || !loading) return
    loading = false
    pending.clear()
  })
  page.on('request', (request) => {
    if (request.isNavigationRequest() && request.frame() === page.mainFrame()) {
      loading = true
      return
    }
    const id = taskOf(request.url())
    if (!id) return
    const settle = request
      .response()
      .then(async (response) => {
        if (response?.ok()) {
          const body = (await response.json().catch(() => undefined)) as ActivityItem | undefined
          // The bounded view carries only the newest human events; the
          // projection reads the complete fixture the page was served.
          if (body?.task)
            latest.set(
              decodeURIComponent(id),
              (completeActivityFor(page, decodeURIComponent(id)) as unknown as ActivityItem | undefined) ?? body,
            )
        }
      })
      .catch(() => undefined)
    const set = pending.get(id) ?? new Set()
    set.add(settle)
    pending.set(id, set)
    void settle.finally(() => set.delete(settle))
  })
  await page.route(nextActionURL, async (route: Route) => {
    const id = new URL(route.request().url()).pathname.split('/')[3]
    for (let tries = 0; tries < 100; tries++) {
      const inflight = [...(pending.get(id) ?? [])]
      if (inflight.length > 0) await Promise.all(inflight)
      else if (latest.has(decodeURIComponent(id))) break
      else {
        const { promise, resolve } = Promise.withResolvers<void>()
        setTimeout(resolve, 20)
        await promise
      }
    }
    const item = latest.get(decodeURIComponent(id))
    if (!item) return route.fulfill({ status: 404, json: { error: 'not found' } })
    return route.fulfill({ json: projectNextAction(item) })
  })
  const route = page.route.bind(page)
  page.route = ((url, handler, options) =>
    route(
      url,
      (target, request) => {
        if (nextActionURL.test(request.url())) return target.fallback()
        const fulfill = target.fulfill.bind(target)
        target.fulfill = (response) =>
          fulfill(response && 'json' in response ? { ...response, json: withCompact(response.json) } : response)
        return handler(target, request)
      },
      options,
    )) as Page['route']
}
