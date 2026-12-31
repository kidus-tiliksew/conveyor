import { ArrowLeft, ArrowRight } from 'lucide-react'
import { type ReactNode, useEffect, useId, useRef, useState } from 'react'
import { type AnswerInput, answerText } from '../../../lib/interview'
import type { InterviewQuestion } from '../../../lib/types'
import { cn } from '../../../lib/utils'
import { Button } from '../../ui/button'
import { Textarea } from '../../ui/input'
import { type Busy, questionKey, useReportUnsaved } from './unsaved'

/** The heading of a step. It takes the focus when the step opens, so a keyboard or a screen reader starts there. */
export function StepHeading({ children, hint }: { children: ReactNode; hint?: ReactNode }) {
  const ref = useRef<HTMLHeadingElement>(null)
  useEffect(() => ref.current?.focus({ preventScroll: true }), [])
  return (
    <div>
      <h1
        ref={ref}
        tabIndex={-1}
        className="text-2xl font-semibold tracking-tight wrap-anywhere outline-none focus-visible:outline-none sm:text-[1.75rem] sm:leading-tight"
      >
        {children}
      </h1>
      {hint && <p className="mt-2 text-base text-muted">{hint}</p>}
    </div>
  )
}

/** What a person entered for each question and did not save, so a look at an earlier answer loses nothing. */
export type TypedAnswers = Map<string, { choice: string; text: string }>

/**
 * One question with its suggested choices, a place for the person's own words,
 * and a skip. The parent keys it by question, so a refused save keeps the answer.
 */
export function QuestionPanel({
  question,
  typed,
  before,
  busy,
  onAnswer,
  onBack,
}: {
  question: InterviewQuestion
  typed: TypedAnswers
  before?: ReactNode
  busy: Busy
  onAnswer: (input: AnswerInput, text: string) => void
  onBack?: () => void
}) {
  const name = useId()
  const [choice, setChoice] = useState(typed.get(question.id)?.choice ?? question.answer?.choice_id ?? '')
  const [text, setText] = useState(typed.get(question.id)?.text ?? question.answer?.text ?? '')
  const enter = (next: { choice: string; text: string }) => {
    typed.set(question.id, next)
    setChoice(next.choice)
    setText(next.text)
  }
  const own = text.trim()
  const chosen = question.choices.find((item) => item.id === choice)
  const answer = chosen?.text ?? own
  useReportUnsaved(questionKey(question.id), question.text, answer === answerText(question) ? '' : answer, true)
  return (
    <form
      data-unsaved={questionKey(question.id)}
      className="space-y-6"
      onSubmit={(event) => {
        event.preventDefault()
        if (busy || !answer) return
        onAnswer(chosen ? { choiceId: chosen.id } : { text: own }, answer)
      }}
    >
      {before}
      <StepHeading>{question.text}</StepHeading>
      <fieldset disabled={Boolean(busy)} className="min-w-0 space-y-2 border-0 p-0">
        <legend className="sr-only">{question.text}</legend>
        {question.choices.map((item) => (
          <label
            key={item.id}
            className={cn(
              'flex min-h-12 cursor-pointer items-center gap-3 rounded-lg border bg-card px-4 py-3 text-base shadow-xs hover:border-edge has-focus-visible:outline-2 has-focus-visible:outline-offset-2 has-focus-visible:outline-primary',
              choice === item.id ? 'border-primary bg-primary-soft' : 'border-border',
            )}
          >
            <input
              type="radio"
              name={name}
              checked={choice === item.id}
              onChange={() => enter({ choice: item.id, text })}
              className="shrink-0 accent-primary outline-none"
            />
            <span className="min-w-0 wrap-anywhere">{item.text}</span>
          </label>
        ))}
        <label className="block pt-1" htmlFor={`${name}-own`}>
          <span className="mb-1 block text-sm text-muted">
            {question.choices.length ? 'Or use your own words' : 'Your answer'}
          </span>
          <Textarea
            id={`${name}-own`}
            value={text}
            rows={3}
            className={cn('px-4 py-3 text-base', choice && text && 'opacity-60')}
            onChange={(event) => enter({ choice: '', text: event.target.value })}
          />
        </label>
      </fieldset>
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" className="h-10 px-5 text-base" disabled={Boolean(busy) || !answer}>
          {busy === 'saving' ? 'Saving' : 'Continue'} <ArrowRight />
        </Button>
        <Button
          type="button"
          variant="ghost"
          className="h-10"
          disabled={Boolean(busy)}
          onClick={() => onAnswer('skip', '')}
        >
          Skip this question
        </Button>
        {onBack && (
          <Button type="button" variant="ghost" className="h-10 sm:ml-auto" disabled={Boolean(busy)} onClick={onBack}>
            <ArrowLeft /> Back
          </Button>
        )}
      </div>
    </form>
  )
}
