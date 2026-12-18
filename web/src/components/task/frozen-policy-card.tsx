import type { ActivityItem, TaskSummaries } from '../../lib/types'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'

function seatFloorBreakdown(policy: NonNullable<TaskSummaries['review_seat_policy']>): string {
  const parts = [`minimum ${policy.minimum_seat_count}`]
  if (policy.planned_seat_count != null) {
    parts.push(`planned ${policy.planned_seat_count}`)
  }
  if (policy.risk_seat_count != null && policy.risk_seat_count > 0) {
    parts.push(`risk ${policy.risk_seat_count}`)
  }
  return parts.join(', ')
}

export function FrozenPolicyCard({ item }: { item: ActivityItem }) {
  const policy = item.task.policy_contract
  const seats = item.summaries?.review_seat_policy
  if (!policy && !seats) {
    return null
  }
  // Mirror Go's PolicyContract.LaterRoundReviewScope(): an absent or empty
  // frozen value on a pre-existing task reads as full, not delta.
  const laterRoundReview = policy?.later_round_review === 'delta' ? 'delta' : 'full'
  const refreshReview = policy?.refresh_review || 'delta'
  const failFast = policy?.review?.fail_fast ? 'on' : 'off'
  const maxBounces = policy && policy.max_bounces > 0 ? String(policy.max_bounces) : 'default'
  const polishMaxLines =
    policy?.advisory_polish_max_lines && policy.advisory_polish_max_lines > 0 ? policy.advisory_polish_max_lines : 200
  const polishSkip = policy?.advisory_polish_skip_review ? `on (${polishMaxLines} lines)` : 'off'

  const floorCount =
    seats?.floor_seat_count ??
    (seats ? Math.max(1, seats.minimum_seat_count, seats.planned_seat_count ?? 0, seats.risk_seat_count ?? 0) : 0)
  const floorSource = seats?.floor_source ?? 'minimum'

  return (
    <Card aria-label="Frozen policy">
      <CardHeader className="py-3">
        <CardTitle className="text-sm">Frozen policy</CardTitle>
      </CardHeader>
      <CardContent className="pb-3">
        <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
          <div>
            <dt className="text-faint">Later review rounds</dt>
            <dd className="font-mono font-medium text-ink">{laterRoundReview}</dd>
          </div>
          <div>
            <dt className="text-faint">Refresh review</dt>
            <dd className="font-mono font-medium text-ink">{refreshReview}</dd>
          </div>
          <div>
            <dt className="text-faint">Fail-fast review</dt>
            <dd className="font-mono font-medium text-ink">{failFast}</dd>
          </div>
          <div>
            <dt className="text-faint">Max bounces</dt>
            <dd className="font-mono font-medium text-ink">{maxBounces}</dd>
          </div>
          <div>
            <dt className="text-faint">Polish skip review</dt>
            <dd className="font-mono font-medium text-ink">{polishSkip}</dd>
          </div>
          {seats && (
            <div className="col-span-2">
              <dt className="text-faint">Review seat floor</dt>
              <dd className="font-medium text-ink">
                <span className="font-mono">
                  {floorCount} ({floorSource})
                </span>
                <span className="ml-1.5 text-faint">— {seatFloorBreakdown(seats)}</span>
              </dd>
            </div>
          )}
        </dl>
      </CardContent>
    </Card>
  )
}
