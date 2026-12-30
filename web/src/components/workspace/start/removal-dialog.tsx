import { useId, useState } from 'react'
import { counted, interviewLine, type LinkChoice, removalPlan, removeRequirement } from '../../../lib/interview'
import type { InterviewState } from '../../../lib/types'
import { Button } from '../../ui/button'
import { Dialog } from '../../ui/dialog'
import type { Busy } from './unsaved'

export type Removal = { kind: 'requirement' | 'decision'; id: string }

/**
 * Shows everything that a removal touches before it is saved. A decision that
 * loses a requirement needs the person's own choice, so no link breaks unseen.
 */
export function RemovalDialog({
  state,
  removal,
  busy,
  onRemove,
  onClose,
}: {
  state: InterviewState
  removal: Removal
  busy: Busy
  onRemove: (next: InterviewState, text: string) => void
  onClose: () => void
}) {
  const name = useId()
  const [choices, setChoices] = useState<Record<string, LinkChoice | undefined>>({})
  const decision = removal.kind === 'decision' ? state.decisions.find((item) => item.id === removal.id) : undefined
  const plan = removal.kind === 'requirement' ? removalPlan(state, removal.id) : { requirements: [], decisions: [] }
  const target = decision?.statement ?? state.requirements.find((item) => item.id === removal.id)?.text ?? ''
  const next =
    removal.kind === 'decision'
      ? { ...state, decisions: state.decisions.filter((item) => item.id !== removal.id) }
      : removeRequirement(state, removal.id, choices)
  const below = plan.requirements.filter((item) => item.id !== removal.id)
  const title = removal.kind === 'decision' ? 'Remove this proposed decision?' : 'Remove this requirement?'
  return (
    <Dialog onClose={onClose} label={title}>
      <div className="space-y-4 px-5 py-4">
        <h2 className="text-base font-semibold tracking-tight">{title}</h2>
        <p className="text-sm wrap-anywhere">{interviewLine(target)}</p>
        {below.length > 0 && (
          <div>
            <p className="text-sm text-muted">This also removes {counted(below.length, 'requirement')} below it:</p>
            <ul className="mt-1 list-disc space-y-1 pl-5 text-sm">
              {below.map((item) => (
                <li key={item.id} className="wrap-anywhere">
                  {interviewLine(item.text)}
                </li>
              ))}
            </ul>
          </div>
        )}
        {plan.decisions.length > 0 && (
          <div className="space-y-3">
            <p className="text-sm text-muted">These proposed decisions serve what you remove. Choose for each one.</p>
            {plan.decisions.map((item) => (
              <fieldset key={item.id} className="rounded-md border border-border px-3 pb-2">
                <legend className="max-w-full px-1 text-sm font-medium wrap-anywhere">
                  {interviewLine(item.statement)}
                </legend>
                {(
                  [
                    ['unlink', 'Keep the decision without this link'],
                    ['remove', 'Remove the decision too'],
                  ] as const
                ).map(([value, label]) => (
                  <label key={value} className="flex min-h-9 items-center gap-2 text-sm">
                    <input
                      type="radio"
                      name={`${name}-${item.id}`}
                      className="accent-primary"
                      checked={choices[item.id] === value}
                      onChange={() => setChoices({ ...choices, [item.id]: value })}
                    />
                    {label}
                  </label>
                ))}
              </fieldset>
            ))}
          </div>
        )}
        <div className="flex justify-end gap-2 border-t border-border pt-4">
          <Button variant="ghost" onClick={onClose}>
            Keep it
          </Button>
          <Button
            variant="danger"
            disabled={Boolean(busy) || !next}
            onClick={() => next && onRemove(next, interviewLine(target))}
          >
            {busy === 'saving' ? 'Saving' : 'Remove'}
          </Button>
        </div>
      </div>
    </Dialog>
  )
}
