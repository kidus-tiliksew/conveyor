import { Shield } from 'lucide-react'
import { useId, useRef, useState } from 'react'
import type { ActivityItem, TaskSummaries } from '../../lib/types'
import { AnchoredPopover } from '../ui/anchored-popover'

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

// The Policy control in the task header's status row: a shield button beside
// the subscription control that opens the task's frozen policy and review seat
// floor in a popover. Task detail renders no policy card
// (component-web-task-surfaces invariant 76; DEC-192). It renders nothing when
// the task has neither a policy contract nor a seat policy. The popover takes
// z-50 so it opens above the z-40 sheet that holds its trigger.
export function TaskPolicyButton({ item }: { item: ActivityItem }) {
  const [open, setOpen] = useState(false)
  const trigger = useRef<HTMLButtonElement>(null)
  const panelId = useId()
  if (!item.task.policy_contract && !item.summaries?.review_seat_policy) {
    return null
  }
  return (
    <>
      {/* A native button, so the popover can hold its ref for placement and
          focus return. It matches the ghost icon buttons beside it. */}
      <button
        ref={trigger}
        type="button"
        aria-label="Policy"
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        onClick={() => setOpen((value) => !value)}
        className="inline-flex size-8 shrink-0 items-center justify-center rounded-md text-muted transition-colors hover:bg-raised/70 hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
      >
        <Shield aria-hidden className="size-3.5" />
      </button>
      {open && (
        <AnchoredPopover
          id={panelId}
          label="Frozen policy"
          trigger={trigger}
          onClose={() => setOpen(false)}
          className="z-50"
        >
          <FrozenPolicyValues item={item} />
        </AnchoredPopover>
      )}
    </>
  )
}

// The values the frozen policy card showed, unchanged.
function FrozenPolicyValues({ item }: { item: ActivityItem }) {
  const policy = item.task.policy_contract
  const seats = item.summaries?.review_seat_policy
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
    <div>
      <p className="mb-2 text-sm font-semibold text-foreground">Frozen policy</p>
      <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
        <div>
          <dt className="text-faint">Later review rounds</dt>
          <dd className="font-mono font-medium text-foreground">{laterRoundReview}</dd>
        </div>
        <div>
          <dt className="text-faint">Refresh review</dt>
          <dd className="font-mono font-medium text-foreground">{refreshReview}</dd>
        </div>
        <div>
          <dt className="text-faint">Fail-fast review</dt>
          <dd className="font-mono font-medium text-foreground">{failFast}</dd>
        </div>
        <div>
          <dt className="text-faint">Max bounces</dt>
          <dd className="font-mono font-medium text-foreground">{maxBounces}</dd>
        </div>
        <div>
          <dt className="text-faint">Polish skip review</dt>
          <dd className="font-mono font-medium text-foreground">{polishSkip}</dd>
        </div>
        {seats && (
          <div className="col-span-2">
            <dt className="text-faint">Review seat floor</dt>
            <dd className="font-medium text-foreground">
              <span className="font-mono">
                {floorCount} ({floorSource})
              </span>
              <span className="ml-1.5 text-faint">— {seatFloorBreakdown(seats)}</span>
            </dd>
          </div>
        )}
      </dl>
    </div>
  )
}
