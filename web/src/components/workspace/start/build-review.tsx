import { ArrowLeft } from 'lucide-react'
import { type ReactNode, useCallback, useEffect, useRef, useState } from 'react'
import { buildInterview, fetchInterviewBuild, InterviewRequestError } from '../../../lib/api'
import { errorMessage } from '../../../lib/errors'
import { counted, interviewLine, modeLabels } from '../../../lib/interview'
import type {
  InterviewBuildApprovals,
  InterviewBuildDecision,
  InterviewBuildProblem,
  InterviewBuildReview,
  InterviewRecord,
} from '../../../lib/types'
import { Badge } from '../../ui/badge'
import { Button } from '../../ui/button'
import { Skeleton } from '../../ui/skeleton'
import type { Editing } from './draft-outline'
import { StepHeading } from './question-panel'
import { RepositoryField } from './repository-field'
import { isAccessRefusal } from './use-interview-draft'

type ModeAnswer = 'proposed' | 'inherited'

function approvalText({ plan_state: plan, merge_approval: merge }: InterviewBuildApprovals) {
  if (plan === 'needed' && merge) return 'You approve its plan and its merge.'
  if (plan === 'needed') return 'You approve its plan. Its merge needs no routine approval.'
  return merge ? 'It needs no plan. You approve its merge.' : 'It needs no routine plan or merge approval.'
}

/**
 * The server's own account of one Build. The page sends back exactly the
 * versions that it shows, and any newer draft or setting needs a new review.
 */
export function BuildReview({
  workspace,
  record,
  saving,
  notices,
  onBack,
  onEdit,
  onRepository,
  onReload,
  onSending,
  onBuilt,
  onAccessRefused,
}: {
  workspace: string
  record: InterviewRecord
  saving: boolean
  /** What the page says about its last save. */
  notices: ReactNode
  onBack: () => void
  onEdit: (editing: Editing) => void
  onRepository: (repository: string) => void
  onReload: () => Promise<unknown>
  /** A Build runs, so the page keeps this review open until the server answers. */
  onSending: (sending: boolean) => void
  onBuilt: () => void
  onAccessRefused: () => void
}) {
  const [loaded, setReview] = useState<InterviewBuildReview>()
  const [loadError, setLoadError] = useState<string>()
  const [reading, setReading] = useState(0)
  const [answer, setAnswer] = useState<ModeAnswer>()
  const [accepted, setAccepted] = useState<ReadonlySet<string>>(new Set())
  const [notice, setNotice] = useState<string>()
  const [refused, setRefused] = useState<InterviewBuildProblem[]>([])
  const [sending, setSending] = useState(false)
  // The server gave no clear answer to a Build, so only a read can unlock the next one.
  const [unknown, setUnknown] = useState(false)
  const locked = useRef(false)
  const mounted = useRef(true)
  const { id, revision } = record
  // A review of an earlier revision never shows, not even for one frame.
  const review = loaded?.revision === revision ? loaded : undefined
  // A selection counts only against the saved repository that it was made from.
  const saved = record.state.repository
  const [picked, setPicked] = useState<{ from: string; name: string }>()
  const repositoryPending = picked !== undefined && picked.from === saved && picked.name !== saved
  const callbacks = useRef({ onReload, onBuilt, onAccessRefused })
  callbacks.current = { onReload, onBuilt, onAccessRefused }

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  const forget = useCallback(() => {
    setReview(undefined)
    setAnswer(undefined)
    setAccepted(new Set())
    setRefused([])
    // The repository field goes with the review and comes back at the saved name.
    setPicked(undefined)
  }, [])

  // `reading` asks for one more read of the same revision.
  useEffect(() => {
    const controller = new AbortController()
    forget()
    setLoadError(undefined)
    fetchInterviewBuild(workspace, id, controller.signal).then(
      (view) => {
        if (controller.signal.aborted) return
        if (view.status === 'built') callbacks.current.onBuilt()
        // Another client saved first, so the outline on this page is old too.
        else if (view.review.revision !== revision) {
          void callbacks.current.onReload().then((latest) => {
            if (!latest && !controller.signal.aborted) setLoadError('The latest draft did not load.')
          })
        } else setReview(view.review)
      },
      (error) => {
        if (controller.signal.aborted) return
        if (isAccessRefusal(error)) callbacks.current.onAccessRefused()
        setLoadError(errorMessage(error, 'The server gave no reason.'))
      },
    )
    return () => controller.abort()
  }, [forget, id, reading, revision, workspace])

  // After an unclear answer, the Build can still have worked. Only a read shows it.
  const settle = async (held: InterviewBuildReview) => {
    try {
      const view = await fetchInterviewBuild(workspace, id)
      if (!mounted.current) return
      if (view.status === 'built') {
        callbacks.current.onBuilt()
        return
      }
      setUnknown(false)
      setNotice('Conveyor did not finish the Build, and nothing was created. You can build again.')
      if (view.review.review_digest !== held.review_digest) {
        setNotice('Conveyor did not finish the Build, and the draft or the workspace changed. Read the review again.')
        await callbacks.current.onReload()
        if (mounted.current) setReading((count) => count + 1)
      }
    } catch {
      if (!mounted.current) return
      setUnknown(true)
      setNotice(
        'Conveyor gave no clear answer, so the Build can be done or not. Check the result before you try again.',
      )
    }
  }

  const hold = async (act: () => Promise<void>) => {
    // The ref refuses a second press that arrives before the button is disabled.
    if (locked.current) return
    locked.current = true
    setSending(true)
    onSending(true)
    try {
      await act()
    } finally {
      locked.current = false
      onSending(false)
      if (mounted.current) setSending(false)
    }
  }

  const build = (shown: InterviewBuildReview) =>
    hold(async () => {
      setNotice(undefined)
      setRefused([])
      const proposed = answer === 'proposed' ? shown.proposed_mode : null
      try {
        await buildInterview(workspace, id, {
          expected_revision: shown.revision,
          review_digest: shown.review_digest,
          requirement_refs: shown.requirements.map((item) => item.ref),
          decision_refs: shown.decisions.map((item) => item.ref),
          human_reviewed_decision_ids: shown.decisions
            .filter((item) => accepted.has(item.local_id))
            .map((item) => item.local_id),
          mode: proposed && { mode: proposed.mode, scope: proposed.scope },
        })
        if (mounted.current) callbacks.current.onBuilt()
      } catch (error) {
        if (!mounted.current) return
        if (isAccessRefusal(error)) callbacks.current.onAccessRefused()
        const known = error instanceof InterviewRequestError && error.status < 500 ? error : undefined
        if (!known || known.code === 'interview_built') {
          await settle(shown)
          return
        }
        setNotice(known.message)
        if (known.code === 'interview_build_stale' || known.code === 'interview_conflict') {
          forget()
          await callbacks.current.onReload()
          if (mounted.current) setReading((count) => count + 1)
          return
        }
        setRefused(known.problems)
      }
    })

  const problems = [...(review?.problems ?? []), ...refused]
  const general = problems.filter((item) => !item.local_id)
  const beside = (localId: string) => problems.filter((item) => item.local_id === localId)
  const settled = review && (review.proposed_mode === null || answer !== undefined)
  const useProposed = answer === 'proposed'
  const permission = (item: InterviewBuildDecision) => (useProposed && item.proposed) || item.inherited
  const waiting = settled
    ? review.decisions.filter((item) => !permission(item).factory_can_decide && !accepted.has(item.local_id)).length
    : 0
  const titles = new Map(review?.requirements.map((item) => [item.requirement_id, item.title]))
  const blocked = !review
    ? ''
    : repositoryPending
      ? 'Use the repository that you selected, or select the saved one again.'
      : review.problems.length > 0
        ? 'Correct the problems in the draft first.'
        : !settled
          ? 'Choose the decision mode first.'
          : waiting > 0
            ? `${counted(waiting, 'decision')} ${waiting === 1 ? 'waits' : 'wait'} for you.`
            : ''

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-3xl space-y-8 px-4 py-8 sm:px-6 lg:py-12">
          {notices}
          <StepHeading hint="Read it once. Build confirms exactly what you see here and starts the first tasks.">
            Here is what Build will create
          </StepHeading>
          {notice && (
            <p role="alert" className="rounded-lg bg-attention-soft px-4 py-3 text-sm">
              {notice}
            </p>
          )}
          {!review && !loadError && (
            <div role="status" aria-label="Loading the review" className="space-y-3">
              <Skeleton className="h-24" />
              <Skeleton className="h-24" />
            </div>
          )}
          {loadError && (
            <div role="alert" className="rounded-lg border border-border bg-card p-4 text-sm">
              <p className="font-medium">The review did not load.</p>
              <p className="mt-1 text-muted">{loadError}</p>
              <Button variant="secondary" className="mt-3" onClick={() => setReading((count) => count + 1)}>
                Try again
              </Button>
            </div>
          )}
          {review && (
            <>
              {general.length > 0 && <Problems problems={general} />}
              <Section title="Repository for the first tasks">
                <RepositoryField
                  key={saved}
                  value={saved}
                  onPick={(name) => setPicked({ from: saved, name })}
                  busy={saving ? 'saving' : sending && 'locked'}
                  action="Use this repository"
                  onChoose={onRepository}
                />
              </Section>

              <Section title="Decision mode">
                {review.proposed_mode ? (
                  <fieldset disabled={sending} className="min-w-0 space-y-2 border-0 p-0">
                    <legend className="mb-2 text-sm text-muted">Who decides engineering choices from now on?</legend>
                    <Choice
                      name="build-mode"
                      checked={answer === 'proposed'}
                      onChange={() => {
                        setAnswer('proposed')
                        setAccepted(new Set())
                      }}
                      label={`Use ${modeLabels[review.proposed_mode.mode]}`}
                      text={
                        review.proposed_mode.scope === 'workspace'
                          ? 'For the whole workspace, also for its other tasks.'
                          : `For the new crate "${review.proposed_mode.crate_name}" only.`
                      }
                    />
                    <Choice
                      name="build-mode"
                      checked={answer === 'inherited'}
                      onChange={() => {
                        setAnswer('inherited')
                        setAccepted(new Set())
                      }}
                      label={`Keep ${modeLabels[review.inherited_mode]}`}
                      text="The workspace mode stays as it is, and Build creates no crate."
                    />
                  </fieldset>
                ) : (
                  <p className="text-sm">
                    The workspace mode stays {modeLabels[review.inherited_mode]}, because nobody proposed another one.
                  </p>
                )}
              </Section>

              <Section title={`Requirements (${review.requirements.length})`}>
                <ul className="space-y-3">
                  {review.requirements.map((item) => (
                    <ReviewItem
                      key={item.ref}
                      title={item.title}
                      problems={beside(item.local_id)}
                      disabled={sending}
                      onEdit={() => onEdit({ kind: 'requirement', id: item.local_id })}
                    >
                      {item.parent_requirement_id && (
                        <p className="text-xs text-muted">
                          Below: {titles.get(item.parent_requirement_id) ?? item.parent_requirement_id}
                        </p>
                      )}
                      {item.statements.map((statement) => (
                        <div key={statement.id}>
                          {statement.statement !== item.title && <Text>{statement.statement}</Text>}
                          {(statement.acceptance_criteria?.length ?? 0) > 0 && (
                            <ul className="mt-1 list-disc space-y-1 pl-5 text-sm text-muted">
                              {statement.acceptance_criteria?.map((check) => (
                                <li key={check.id} className="whitespace-pre-wrap wrap-anywhere">
                                  {check.statement}
                                </li>
                              ))}
                            </ul>
                          )}
                        </div>
                      ))}
                      <FullText label="Show the whole document" text={item.content} />
                    </ReviewItem>
                  ))}
                </ul>
              </Section>

              {review.decisions.length > 0 && (
                <Section title={`Decisions (${review.decisions.length})`}>
                  <ul className="space-y-3">
                    {review.decisions.map((item) => {
                      const { factory_can_decide: free, reason, question } = permission(item)
                      return (
                        <ReviewItem
                          key={item.ref}
                          title={item.summary}
                          problems={beside(item.local_id)}
                          disabled={sending}
                          onEdit={() => onEdit({ kind: 'decision', id: item.local_id })}
                        >
                          <p className="flex flex-wrap gap-1.5">
                            <Badge>{item.kind === 'architecture' ? 'Architecture choice' : 'Routine choice'}</Badge>
                            <Badge>{item.author_kind === 'human' ? 'A person wrote it' : 'An agent wrote it'}</Badge>
                          </p>
                          {item.statement !== item.summary && <Text>{item.statement}</Text>}
                          <Detail label="Why" text={item.context} />
                          <Detail label="Turned down" text={item.alternatives_rejected} />
                          <Detail label="When it is done" text={item.target_state} />
                          <Detail label="While it is in progress" text={item.transition_rules} />
                          <Detail label="How to go back" text={item.rollback_plan} />
                          <Detail
                            label="Serves"
                            text={item.requirement_ids.map((link) => titles.get(link) ?? link).join('\n')}
                          />
                          <Detail
                            label="The draft does not state"
                            text={item.not_stated.map((field) => field.replace(/[._]/g, ' ')).join(', ')}
                          />
                          {!settled ? (
                            <p className="text-sm text-muted">Choose the decision mode to see who decides this.</p>
                          ) : free ? (
                            <p className="text-sm text-muted">Conveyor makes this decision in the mode you chose.</p>
                          ) : (
                            <div className="rounded-md bg-primary-soft px-3 py-2.5 text-sm">
                              <p className="font-medium">You decide this one</p>
                              {question && <p className="mt-1 whitespace-pre-wrap wrap-anywhere">{question}</p>}
                              {reason && (
                                <p className="mt-1 text-xs text-muted wrap-anywhere">Why Conveyor asks: {reason}.</p>
                              )}
                              <label className="mt-2 flex min-h-9 cursor-pointer items-center gap-2 font-medium">
                                <input
                                  type="checkbox"
                                  className="size-4 shrink-0 accent-primary"
                                  disabled={sending}
                                  checked={accepted.has(item.local_id)}
                                  onChange={(event) => {
                                    const next = new Set(accepted)
                                    if (event.target.checked) next.add(item.local_id)
                                    else next.delete(item.local_id)
                                    setAccepted(next)
                                  }}
                                />
                                I read this decision and take it as mine
                              </label>
                            </div>
                          )}
                        </ReviewItem>
                      )
                    })}
                  </ul>
                </Section>
              )}

              <Section title={`First tasks (${review.tasks.length})`}>
                <ul className="space-y-3">
                  {review.tasks.map((item) => (
                    <ReviewItem key={item.local_id} title={item.title} problems={[]}>
                      <p className="text-sm text-muted">
                        {item.repository ? `In ${item.repository}. ` : 'No repository yet. '}
                        {settled
                          ? approvalText((useProposed && item.proposed) || item.inherited)
                          : 'Choose the decision mode to see its approvals.'}
                      </p>
                      <Detail
                        label="Serves"
                        text={item.requirement_ids.map((link) => titles.get(link) ?? link).join('\n')}
                      />
                      <FullText label="Show the task description" text={item.body} />
                    </ReviewItem>
                  ))}
                </ul>
                <p className="mt-3 text-sm text-muted">
                  The risk policy of the workspace can still require people to approve a merge.
                </p>
              </Section>

              {record.undecided_topics.length > 0 && (
                <Section title="Not decided yet">
                  <p className="text-sm text-muted">Build creates nothing for these topics:</p>
                  <ul className="mt-1 list-disc space-y-1 pl-5 text-sm">
                    {record.undecided_topics.map((topic) => (
                      <li key={topic.question_id} className="wrap-anywhere">
                        {interviewLine(topic.topic)}
                      </li>
                    ))}
                  </ul>
                </Section>
              )}
            </>
          )}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center gap-x-4 gap-y-2 border-t border-border bg-card px-4 py-3 sm:px-6">
        <Button variant="ghost" className="h-10" disabled={sending} onClick={onBack}>
          <ArrowLeft /> Back
        </Button>
        <p id="build-state" className="min-w-0 flex-1 text-right text-sm text-muted" aria-live="polite">
          {blocked}
        </p>
        {unknown && review ? (
          <Button className="h-10 px-5 text-base" disabled={sending} onClick={() => void hold(() => settle(review))}>
            {sending ? 'Checking' : 'Check the result'}
          </Button>
        ) : (
          <Button
            className="h-10 px-5 text-base"
            aria-describedby="build-state"
            disabled={!review || Boolean(blocked) || sending || saving}
            onClick={() => review && void build(review)}
          >
            {sending ? 'Building' : 'Build'}
          </Button>
        )}
      </div>
    </div>
  )
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section aria-label={title}>
      <h2 className="mb-3 text-lg font-semibold tracking-tight">{title}</h2>
      {children}
    </section>
  )
}

function ReviewItem({
  title,
  problems,
  disabled,
  onEdit,
  children,
}: {
  title: string
  problems: InterviewBuildProblem[]
  disabled?: boolean
  onEdit?: () => void
  children: ReactNode
}) {
  return (
    <li className="space-y-2 rounded-lg border border-border bg-card px-4 py-3 shadow-xs">
      <div className="flex items-start justify-between gap-3">
        <h3 className="min-w-0 pt-1 text-base font-medium wrap-anywhere">{title}</h3>
        {onEdit && (
          <Button variant="ghost" size="sm" disabled={disabled} aria-label={`Change: ${title}`} onClick={onEdit}>
            Change
          </Button>
        )}
      </div>
      {children}
      {problems.length > 0 && <Problems problems={problems} />}
    </li>
  )
}

function Problems({ problems }: { problems: InterviewBuildProblem[] }) {
  return (
    <ul role="alert" className="space-y-1 rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
      {problems.map((item) => (
        <li key={item.message} className="wrap-anywhere">
          {item.message}
        </li>
      ))}
    </ul>
  )
}

function Text({ children }: { children: string }) {
  return <p className="text-sm whitespace-pre-wrap wrap-anywhere">{children}</p>
}

function Detail({ label, text }: { label: string; text: string }) {
  if (!text.trim()) return null
  return (
    <div className="text-sm">
      <p className="text-xs font-medium text-muted">{label}</p>
      <Text>{text}</Text>
    </div>
  )
}

function FullText({ label, text }: { label: string; text: string }) {
  return (
    <details>
      <summary className="cursor-pointer text-xs text-muted">{label}</summary>
      <pre className="mt-2 rounded-md bg-surface p-3 font-mono text-xs whitespace-pre-wrap wrap-anywhere">{text}</pre>
    </details>
  )
}

function Choice({
  name,
  checked,
  label,
  text,
  onChange,
}: {
  name: string
  checked: boolean
  label: string
  text: string
  onChange: () => void
}) {
  return (
    <label className="flex min-h-12 cursor-pointer items-start gap-3 rounded-lg border border-border bg-card px-4 py-3 has-checked:border-primary has-checked:bg-primary-soft">
      <input type="radio" name={name} checked={checked} onChange={onChange} className="mt-1 shrink-0 accent-primary" />
      <span className="min-w-0">
        <span className="block text-sm font-medium">{label}</span>
        <span className="block text-sm text-muted wrap-anywhere">{text}</span>
      </span>
    </label>
  )
}
