import { ArrowRight } from 'lucide-react'
import { useId, useState } from 'react'
import { modeLabels, scopeText } from '../../../lib/interview'
import type { InterviewDecisionMode, InterviewModeProposal, InterviewModeScope } from '../../../lib/types'
import { cn } from '../../../lib/utils'
import { Button } from '../../ui/button'
import { StepHeading } from './question-panel'
import { type Busy, useReportUnsaved } from './unsaved'

const stops: InterviewDecisionMode[] = ['ask', 'auto', 'product_only']

const hints: Record<InterviewDecisionMode, string> = {
  ask: 'Conveyor proposes each engineering choice and waits for you.',
  auto: 'Conveyor makes routine engineering choices and asks you about the big ones.',
  product_only: 'Conveyor makes the engineering choices. You get questions only about the product and safety.',
}

function decider(mode: InterviewDecisionMode, kind: 'routine' | 'architecture') {
  if (mode === 'ask') return false
  return mode === 'product_only' || kind === 'routine'
}

/**
 * The three-stop dial. It starts on no stop when nobody chose a mode, because a
 * position that a person did not pick is not an answer. It saves a proposal
 * only: the mode changes when a person agrees to it in the Build review.
 */
export function ModeDial({
  proposal,
  scope,
  busy,
  onSave,
  onSkip,
}: {
  proposal: InterviewModeProposal | null
  scope: InterviewModeScope
  busy: Busy
  onSave: (mode: InterviewDecisionMode) => void
  onSkip: () => void
}) {
  const name = useId()
  const [mode, setMode] = useState<InterviewDecisionMode | undefined>(proposal?.mode)
  const changed = mode !== undefined && mode !== proposal?.mode
  useReportUnsaved('mode', 'Decision mode', changed ? modeLabels[mode] : '')
  const rows: [string, boolean][] = mode
    ? [
        ['Routine engineering choices', decider(mode, 'routine')],
        ['Architecture choices that are hard to change later', decider(mode, 'architecture')],
        ['Changes to a confirmed requirement or to your own decisions', false],
        ['Cost, access to data, and acts that nobody can undo', false],
      ]
    : []
  return (
    <form
      data-unsaved="mode"
      className="space-y-6"
      onSubmit={(event) => {
        event.preventDefault()
        if (!mode || busy) return
        if (changed) onSave(mode)
        else onSkip()
      }}
    >
      <StepHeading hint={`This is a proposal for ${scopeText(scope)}. Nothing changes until you agree to it in Build.`}>
        How much of the engineering do you want to decide?
      </StepHeading>
      <fieldset disabled={Boolean(busy)} className="min-w-0 border-0 p-0">
        <legend className="sr-only">Decision mode</legend>
        <div className="grid grid-cols-3 gap-1 rounded-lg bg-raised p-1">
          {stops.map((stop) => (
            <label
              key={stop}
              className={cn(
                'flex min-h-11 cursor-pointer items-center justify-center rounded-md px-1 text-center text-base font-medium has-focus-visible:outline-2 has-focus-visible:outline-offset-2 has-focus-visible:outline-primary',
                mode === stop ? 'bg-card text-foreground shadow-sm' : 'text-muted hover:text-foreground',
              )}
            >
              <input
                type="radio"
                name={name}
                className="sr-only"
                checked={mode === stop}
                onChange={() => setMode(stop)}
              />
              {modeLabels[stop]}
            </label>
          ))}
        </div>
      </fieldset>
      <div aria-live="polite">
        {mode ? (
          <>
            <p className="text-base">{hints[mode]}</p>
            <dl className="mt-3 divide-y divide-border">
              {rows.map(([label, conveyor]) => (
                <div key={label} className="flex items-baseline justify-between gap-4 py-2.5 text-sm">
                  <dt className="min-w-0 text-foreground">{label}</dt>
                  <dd className={cn('shrink-0', conveyor ? 'text-muted' : 'font-medium text-primary')}>
                    {conveyor ? 'Conveyor decides' : 'You decide'}
                  </dd>
                </div>
              ))}
            </dl>
            <p className="mt-3 text-sm text-muted">
              {mode === 'product_only' && 'Routine plan and merge approvals start off. '}
              Approvals that the risk policy of the workspace requires stay on in every mode.
            </p>
          </>
        ) : (
          <p className="text-sm text-muted">Choose one to see who decides what.</p>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" className="h-10 px-5 text-base" disabled={Boolean(busy) || !mode}>
          {busy === 'saving' ? 'Saving' : 'Continue'} <ArrowRight />
        </Button>
        <Button type="button" variant="ghost" className="h-10" disabled={Boolean(busy)} onClick={onSkip}>
          {proposal ? 'Keep it as it is' : 'Skip this choice'}
        </Button>
      </div>
    </form>
  )
}
