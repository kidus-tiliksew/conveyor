import { useId } from 'react'
import type { FindingAdjudicationResolution, FindingDisputeDetails, FindingLedgerEntry } from '../../lib/types'
import { cn } from '../../lib/utils'
import { Button } from '../ui/button'
import { Textarea } from '../ui/input'
import type { AdjudicationAnswer } from './choice-bodies'

const resolutionLabels: { value: FindingAdjudicationResolution; label: string }[] = [
  { value: 'upheld', label: 'Upheld' },
  { value: 'overruled', label: 'Overruled' },
  { value: 'wont_fix', label: "Won't fix" },
]

export function selectDisputedFindings(entries: FindingLedgerEntry[]): FindingLedgerEntry[] {
  return entries.filter((entry) => entry.status === 'disputed')
}

export function canRetryClearedApproval(entries: FindingLedgerEntry[]): boolean {
  if (entries.length === 0 || selectDisputedFindings(entries).length > 0) return false
  const hasBlockingUnresolved = entries.some(
    (entry) =>
      (entry.severity === 'p1' || entry.severity === 'p2') &&
      (entry.status === 'open' || (entry.status === 'operator_decided' && entry.operator_resolution === 'upheld')),
  )
  if (hasBlockingUnresolved) return false
  return entries.some((entry) => entry.status === 'operator_decided')
}

export function AdjudicationList({
  entries,
  answers,
  approveIfCleared,
  retryClearedApproval,
  disputeDetails,
  loading,
  error,
  disabled,
  onRetry,
  onAnswer,
  onApproveIfClearedChange,
}: {
  entries: FindingLedgerEntry[]
  answers: Record<string, AdjudicationAnswer>
  approveIfCleared: boolean
  retryClearedApproval?: boolean
  disputeDetails?: FindingDisputeDetails
  loading?: boolean
  error?: unknown
  disabled?: boolean
  onRetry?: () => void
  onAnswer: (findingId: string, answer: AdjudicationAnswer) => void
  onApproveIfClearedChange: (value: boolean) => void
}) {
  const prefix = useId()
  const answered = entries.filter((entry) => {
    const answer = answers[entry.finding_id]
    return Boolean(answer?.resolution && answer.rationale.trim())
  }).length

  return (
    <div data-adjudication-list className="min-w-0 space-y-2">
      {disputeDetails && (disputeDetails.review_round || disputeDetails.head_sha || disputeDetails.rationale) && (
        <div className="space-y-0.5 rounded-md border border-border bg-muted/30 px-3 py-2 text-xs text-muted">
          {(disputeDetails.review_round || disputeDetails.head_sha) && (
            <p className="font-medium text-foreground [overflow-wrap:anywhere]">
              {disputeDetails.review_round ? `Round ${disputeDetails.review_round}` : 'Disputed review'}
              {disputeDetails.head_sha ? ` · ${disputeDetails.head_sha.slice(0, 8)}` : ''}
            </p>
          )}
          {disputeDetails.rationale && <p className="[overflow-wrap:anywhere]">{disputeDetails.rationale}</p>}
        </div>
      )}
      {loading ? (
        <p role="status" className="text-xs text-muted">
          Loading disputed findings…
        </p>
      ) : error != null ? (
        <div className="flex flex-wrap items-center gap-2 text-xs">
          <span className="text-failure">Could not load disputed findings.</span>
          {onRetry && (
            <Button size="sm" variant="secondary" onClick={onRetry}>
              Retry
            </Button>
          )}
        </div>
      ) : entries.length === 0 ? (
        <p className="text-xs text-muted">
          {retryClearedApproval
            ? 'All disputed findings are already decided. Submit to finish approving this task.'
            : 'No disputed findings to adjudicate.'}
        </p>
      ) : (
        <>
          <p className="text-xs text-muted">
            Choose a resolution and enter a rationale for each disputed finding. {answered} of {entries.length}{' '}
            answered.
          </p>
          <ul className="space-y-2">
            {entries.map((entry, index) => {
              const name = `${prefix}-resolution-${index}`
              const current = answers[entry.finding_id] ?? { rationale: '' }
              return (
                <li key={entry.finding_id} data-adjudication-entry={entry.finding_id}>
                  <fieldset className="min-w-0 space-y-2 rounded-md border border-border px-3 py-2">
                    <legend className="sr-only">{entry.finding_id}</legend>
                    <div className="min-w-0 space-y-0.5">
                      <p className="text-xs font-medium text-muted [overflow-wrap:anywhere]">
                        <span className="font-mono text-foreground">{entry.finding_id}</span>
                        {' · '}
                        <span className="uppercase">{entry.severity}</span>
                        {entry.location ? ` · ${entry.location}` : ''}
                        {entry.ac_ref ? ` · ${entry.ac_ref}` : ''}
                      </p>
                      <p className="text-sm [overflow-wrap:anywhere]">{entry.problem}</p>
                      {entry.requested_fix && (
                        <p className="text-xs text-muted [overflow-wrap:anywhere]">
                          Requested fix: {entry.requested_fix}
                        </p>
                      )}
                      {entry.disposition_reason && (
                        <p className="text-xs text-muted [overflow-wrap:anywhere]">
                          Dispute reason: {entry.disposition_reason}
                        </p>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-2">
                      {resolutionLabels.map((option) => {
                        const checked = current.resolution === option.value
                        return (
                          <label
                            key={option.value}
                            className={cn(
                              'inline-flex min-h-8 cursor-pointer items-center gap-2 rounded-md border px-3 py-1.5 text-sm',
                              checked ? 'border-primary/60 bg-primary-soft' : 'border-border',
                              disabled && 'cursor-not-allowed opacity-60',
                            )}
                          >
                            <input
                              className="size-4 accent-primary"
                              type="radio"
                              name={name}
                              value={option.value}
                              checked={checked}
                              disabled={disabled}
                              onChange={() => onAnswer(entry.finding_id, { ...current, resolution: option.value })}
                            />
                            {option.label}
                          </label>
                        )
                      })}
                    </div>
                    <Textarea
                      aria-label={`Rationale for ${entry.finding_id}`}
                      placeholder="Rationale"
                      className="min-h-14 text-sm"
                      disabled={disabled}
                      value={current.rationale}
                      onChange={(event) => onAnswer(entry.finding_id, { ...current, rationale: event.target.value })}
                    />
                  </fieldset>
                </li>
              )
            })}
          </ul>
          <label
            className={cn(
              'flex min-h-8 cursor-pointer items-center gap-2 text-sm',
              disabled && 'cursor-not-allowed opacity-60',
            )}
          >
            <input
              type="checkbox"
              className="size-4 accent-primary"
              checked={approveIfCleared}
              disabled={disabled}
              onChange={(event) => onApproveIfClearedChange(event.target.checked)}
            />
            <span>Approve task if all blocking findings are cleared</span>
          </label>
        </>
      )}
    </div>
  )
}
