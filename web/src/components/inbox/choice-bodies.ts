import { defaultReasonCode, planRevisionReasonCodes } from '../../lib/contracts'
import type {
  DispositionAnswer,
  FindingAdjudicationResolution,
  FindingLedgerEntry,
  NextActionDetails,
} from '../../lib/types'

export interface AdjudicationAnswer {
  resolution?: FindingAdjudicationResolution
  rationale: string
}

export interface AdjudicationState {
  findings: FindingLedgerEntry[]
  answers: Record<string, AdjudicationAnswer>
  approveIfCleared: boolean
  retryClearedApproval?: boolean
}

// The request body each server choice needs, keyed by the choice id the
// server's catalogue states (internal/nextaction/choices.go). The server owns
// the label, the effect, the method, the path and whether the caller may act;
// this registry only builds the body and says whether the act needs typed input.
// A choice whose id resolves to no body renders disabled, so a server-added act
// is never posted with a guessed body (DEC-61; component-next-action invariant 32).
export interface ChoiceBody {
  // Typed input the act carries. `required` input blocks sending while empty.
  // Input longer than `maxLength` characters blocks sending too.
  input?: { label: string; required: boolean; maxLength?: number }
  // A second required line that the act carries before its input. Sending
  // stays blocked while either one is blank.
  secondInput?: { label: string }
  // Acts the server deduplicates by request id carry one per send.
  idempotent?: boolean
  // `details` is the next action's own; a body built from server state reads it there.
  // `answers` holds the operator's answer for each attempt of a disposition set, by run ID.
  body: (
    input: string,
    requestId: string,
    details?: NextActionDetails,
    answers?: Record<string, DispositionAnswer>,
    adjudication?: AdjudicationState,
    secondInput?: string,
  ) => Record<string, unknown> | undefined
  // Why the act cannot be sent from the state the server stated, or undefined when it can.
  unavailable?: (details?: NextActionDetails) => string | undefined
  // An act whose request a dedicated dialog builds: the choice opens that
  // dialog instead of posting `body`.
  dialog?: 'restart'
  // An act whose composer asks for structured answers above or instead of its typed input.
  composer?: 'dispositions' | 'adjudications'
}

// Recording dispositions answers every attempt of the disposition set the
// server states at row 11, with one reason, in one request
// (component-next-action invariant 15; DEC-133(1)). The client copies each
// entry's binding and reads no verification record. Without a set the act
// stays disabled with the server's refusal.
const recordDispositions: ChoiceBody = {
  input: { label: 'Reason', required: true },
  idempotent: true,
  composer: 'dispositions',
  unavailable: (details) =>
    details?.dispositions?.length
      ? undefined
      : (details?.refusals?.find((refusal) => refusal.choice === 'record_dispositions')?.text ??
        'Take this from the task page.'),
  body: (input, requestId, details, answers) => {
    const entries = details?.dispositions ?? []
    if (entries.length === 0 || entries.some((entry) => !answers?.[entry.run_id]))
      throw new Error('Record an answer for each attempt.')
    return {
      request_id: requestId,
      verification: {
        reason: input.trim(),
        dispositions: entries.map((entry) => ({
          context_id: entry.context_id,
          run_id: entry.run_id,
          operation_ids: entry.operation_ids ?? [],
          input_digest: entry.input_digest,
          disposition: answers?.[entry.run_id],
        })),
      },
    }
  },
}

const adjudicateFindings: ChoiceBody = {
  composer: 'adjudications',
  body: (_input, _requestId, _details, _answers, adjudication) => {
    const findings = adjudication?.findings ?? []
    const answers = adjudication?.answers ?? {}
    if (findings.length === 0 && adjudication?.retryClearedApproval) {
      return {
        adjudications: [],
        approve_if_cleared: true,
      }
    }
    if (
      findings.length === 0 ||
      findings.some(
        (finding) => !answers[finding.finding_id]?.resolution || !answers[finding.finding_id]?.rationale.trim(),
      )
    ) {
      throw new Error('Choose a resolution and enter a rationale for each disputed finding.')
    }
    return {
      adjudications: findings.map((finding) => ({
        finding_id: finding.finding_id,
        resolution: answers[finding.finding_id].resolution,
        rationale: answers[finding.finding_id].rationale.trim(),
      })),
      approve_if_cleared: Boolean(adjudication?.approveIfCleared),
    }
  },
}

// Both decisions on a change to approved checks name the exact change that the
// server stated, so an answer never covers a change the person did not see.
function kitChangeBinding(details?: NextActionDetails) {
  const { base_sha, head_sha, change_digest } = details?.kit_change ?? {}
  return base_sha && head_sha && change_digest ? { base_sha, head_sha, change_digest } : undefined
}

function kitChangeDecision(decision: 'approve' | 'reject'): ChoiceBody {
  return {
    input: decision === 'reject' ? { label: 'Reason', required: true, maxLength: 1000 } : undefined,
    unavailable: (details) =>
      kitChangeBinding(details) ? undefined : 'Conveyor did not say which change this decides. Reload the task.',
    body: (input, _requestId, details) => {
      const binding = kitChangeBinding(details)
      if (!binding) throw new Error('Conveyor did not say which change this decides.')
      return { decision, ...binding, ...(decision === 'reject' ? { reason: input.trim() } : {}) }
    },
  }
}

const review = (action: string, reasonCode: string) => (input: string) => ({
  action,
  reason_code: reasonCode,
  comment: input.trim(),
})

export const choiceBodies: Record<string, ChoiceBody> = {
  approve: { body: review('approve', defaultReasonCode.approve) },
  redirect: { input: { label: 'Guidance', required: true }, body: review('redirect', defaultReasonCode.redirect) },
  // Every gate offers the same Reject, but the plan-revision gate accepts only
  // its own reason code (req-operator-next-action REQ-2).
  reject: {
    input: { label: 'Rejection note', required: false },
    body: (input, _requestId, details) =>
      review(
        'reject',
        details?.gate_kind === 'plan_revision' ? planRevisionReasonCodes.reject : defaultReasonCode.reject,
      )(input),
  },
  approve_revision: {
    input: { label: 'Revision direction', required: false },
    body: review('redirect', planRevisionReasonCodes.approve),
  },
  decline: {
    input: { label: 'Implementation direction', required: true },
    body: review('redirect', planRevisionReasonCodes.decline),
  },
  request_changes: {
    input: { label: 'Changes you want', required: true },
    body: (input) => ({ feedback: input.trim() }),
  },
  merge: { body: () => undefined },
  fix_merge_conflict: { body: () => undefined },
  redispatch: { body: () => undefined },
  // Start over opens the task's restart dialog, which builds the request with
  // its reason, note and request ID (component-web-task-surfaces, Task header).
  start_over: { dialog: 'restart', body: () => undefined },
  close: { input: { label: 'Reason', required: true }, body: (input) => ({ reason: input.trim() }) },
  answer: {
    input: { label: 'Direction', required: true },
    idempotent: true,
    body: (input, requestId) => ({ request_id: requestId, direction: input.trim() }),
  },
  // `recover` is stated against a work order (recover) or the task (redispatch);
  // both accept a request id, and the redispatch route ignores it.
  recover: { idempotent: true, body: (_input, requestId) => ({ request_id: requestId }) },
  // The recover route adds the named task as a dependency with the reason as
  // its direction, and recovers the order in the same act.
  wait_for_task: {
    input: { label: 'Reason', required: true },
    secondInput: { label: 'Task ID' },
    idempotent: true,
    body: (input, requestId, _details, _answers, _adjudication, taskId = '') => ({
      request_id: requestId,
      direction: input.trim(),
      wait_for_task_id: taskId.trim(),
    }),
  },
  recover_round: { idempotent: true, body: (_input, requestId) => ({ request_id: requestId }) },
  // The route retries every failed summary of the task. It reads only the
  // request ID, and it answers a repeated ID without a second retry.
  retry_delivery: { idempotent: true, body: (_input, requestId) => ({ request_id: requestId }) },
  retry_round: {
    input: { label: 'Reason', required: true },
    idempotent: true,
    body: (input, requestId) => ({ request_id: requestId, reason: input.trim() }),
  },
  record_dispositions: recordDispositions,
  adjudicate_findings: adjudicateFindings,
  approve_kit_change: kitChangeDecision('approve'),
  reject_kit_change: kitChangeDecision('reject'),
}

// A task-context proposal choice names its target in the id
// (component-next-action, Public surfaces): confirm:task_context:<kind>:<target-id>.
// Its route takes no body, so only the documented kinds resolve; a document
// proposal id or any other unregistered form stays without a body.
const taskContextChoice = /^(confirm|dismiss):task_context:(requirement|system_design):.+$/
const taskContextBody: ChoiceBody = { body: () => undefined }

// The body contract for one server choice id, or undefined when this client
// cannot build it (component-web-task-surfaces, Next-action card).
export function choiceBody(id: string): ChoiceBody | undefined {
  if (Object.hasOwn(choiceBodies, id)) return choiceBodies[id]
  return taskContextChoice.test(id) ? taskContextBody : undefined
}
