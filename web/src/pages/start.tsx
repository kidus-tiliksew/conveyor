import { type QueryClient, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, type ShouldBlockFn, useBlocker, useNavigate, useSearch } from '@tanstack/react-router'
import { ChevronUp, SlidersHorizontal } from 'lucide-react'
import { type ReactNode, useCallback, useEffect, useRef, useState } from 'react'
import { callerIdentityQueryOptions, useWorkspaceSelection } from '../components/app-shell'
import { Button } from '../components/ui/button'
import { Dialog } from '../components/ui/dialog'
import { ErrorState } from '../components/ui/error-state'
import { Skeleton } from '../components/ui/skeleton'
import { BuildReview } from '../components/workspace/start/build-review'
import { DraftOutline, type Editing } from '../components/workspace/start/draft-outline'
import { Handoff } from '../components/workspace/start/handoff'
import { ModeDial } from '../components/workspace/start/mode-dial'
import { QuestionPanel, StepHeading, type TypedAnswers } from '../components/workspace/start/question-panel'
import { RepositoryField } from '../components/workspace/start/repository-field'
import { ResumeInterviews } from '../components/workspace/start/resume-list'
import { type Busy, UnsavedProvider, useUnsaved } from '../components/workspace/start/unsaved'
import {
  type InterviewDraft,
  type SaveProblem,
  useInterviewDraft,
} from '../components/workspace/start/use-interview-draft'
import { fetchInterviewBuild } from '../lib/api'
import {
  addBehaviorQuestion,
  answerQuestion,
  answerText,
  counted,
  currentQuestion,
  emptyInterview,
  goalQuestion,
  modeLabels,
  modeScope,
  outlineCounts,
  proposeMode,
  scopeText,
  setAsideCount,
} from '../lib/interview'
import type { InterviewProjectKind, InterviewRecord, InterviewState } from '../lib/types'
import { cn } from '../lib/utils'

export type StartSearch = { interview?: string; area?: boolean }

export function validateStartSearch(search: Record<string, unknown>): StartSearch {
  return {
    interview:
      typeof search.interview === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(search.interview)
        ? search.interview
        : undefined,
    area: search.area === true || search.area === 'true' ? true : undefined,
  }
}

/** The full-screen interview for a new workspace, a new area, or a saved draft. */
export function StartPage() {
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const identity = useQuery({ ...callerIdentityQueryOptions(workspace), enabled: Boolean(workspace) })
  const capabilities = identity.status === 'success' ? (identity.data.capabilities ?? []) : []
  const has = (name: string) => capabilities.includes(name)
  const allowed = has('view_workspace') && has('propose_documents')
  // A person can lose the right while text is not saved. The page then hides
  // its controls and keeps the text, in case the next read allows it again.
  const [opened, setOpened] = useState(false)
  useEffect(() => {
    if (allowed) setOpened(true)
  }, [allowed])
  const recheck = useCallback(
    () => void client.invalidateQueries({ queryKey: callerIdentityQueryOptions(workspace).queryKey }),
    [client, workspace],
  )
  return (
    <>
      {!allowed && (
        <div className="flex h-full flex-col">
          <TopBar>
            <LeaveLink />
          </TopBar>
          {identity.status === 'pending' ? (
            <div aria-busy="true" className="mx-auto w-full max-w-xl space-y-3 px-4 pt-16">
              <Skeleton className="h-8" />
              <Skeleton className="h-32" />
            </div>
          ) : (
            <ErrorState
              title={identity.status === 'error' ? 'Your access did not load' : 'You cannot run an interview here'}
              error={identity.error}
              fallback="Ask a person who manages this workspace for the right to propose documents."
              onRetry={() => void identity.refetch()}
              retrying={identity.isFetching}
            />
          )}
        </div>
      )}
      {(allowed || opened) && (
        <div className={allowed ? 'h-full' : 'hidden'}>
          <UnsavedProvider>
            <StartInterview
              workspace={workspace}
              canBuild={has('confirm_documents') && has('create_tasks')}
              onAccessRefused={recheck}
            />
          </UnsavedProvider>
        </div>
      )}
    </>
  )
}

function TopBar({ children }: { children: ReactNode }) {
  const { workspace } = useWorkspaceSelection()
  return (
    <header className="flex min-h-14 shrink-0 items-center gap-3 border-b border-border px-4 sm:px-6">
      <p className="min-w-0 flex-1 truncate text-sm">
        <span className="font-semibold">Start</span> <span className="text-muted">{workspace}</span>
      </p>
      <div className="flex shrink-0 items-center gap-1 sm:gap-2">{children}</div>
    </header>
  )
}

function LeaveLink({ children = 'Go to the board' }: { children?: ReactNode }) {
  const { workspace } = useWorkspaceSelection()
  return (
    <Link
      to="/w/$workspaceId/"
      params={{ workspaceId: workspace }}
      className="rounded-md px-2.5 py-2 text-sm font-medium text-muted hover:bg-raised/70 hover:text-foreground"
    >
      {children}
    </Link>
  )
}

// Build changes the documents, tasks, crates, and mode of the workspace. The
// requirement reads go away completely, because the Requirements page picks its
// first document from whatever list it finds.
function forgetBeforeBuild(client: QueryClient, workspace: string) {
  for (const family of ['requirements', 'requirement', 'interviews'])
    client.removeQueries({ queryKey: [family, workspace] })
  for (const family of [
    'decisions',
    'decision-citations',
    'pending-proposals',
    'tasks',
    'activity',
    'task-map',
    'crates',
    'decision-mode',
    'workspace',
    'workspace-config',
  ])
    void client.invalidateQueries({ queryKey: [family, workspace] })
}

type View = 'interview' | 'mode' | 'review'

function StartInterview({
  workspace,
  canBuild,
  onAccessRefused,
}: {
  workspace: string
  canBuild: boolean
  onAccessRefused: () => void
}) {
  const client = useQueryClient()
  const navigate = useNavigate()
  const { interview: interviewId, area } = useSearch({ from: '/w/$workspaceId/start' })
  const draft = useInterviewDraft(workspace, interviewId, onAccessRefused)
  const { record, saving, problem } = draft
  const { entries: unsaved, outline: outlineText } = useUnsaved()
  const [kind, setKind] = useState<InterviewProjectKind>(area ? 'existing' : 'new')
  const [view, setView] = useState<View>('interview')
  const [revisit, setRevisit] = useState<string>()
  const [modeSkipped, setModeSkipped] = useState(false)
  const [editing, setEditing] = useState<Editing>()
  const [outlineOpen, setOutlineOpen] = useState(false)
  // A newer draft closes the open forms, whose text the notice then shows.
  const [generation, setGeneration] = useState(0)
  const [kept, setKept] = useState<{ label: string; text: string }[]>([])
  const [status, setStatus] = useState('')
  const step = useRef<HTMLDivElement>(null)
  const leaving = useRef(false)
  const free = useRef(false)
  const typed = useRef<TypedAnswers>(new Map())

  // Another interview in the same tab starts with none of the earlier page state.
  const shown = useRef(interviewId)
  useEffect(() => {
    if (shown.current === interviewId || (record && record.id === interviewId)) {
      shown.current = interviewId
      return
    }
    shown.current = interviewId
    setView('interview')
    setRevisit(undefined)
    setModeSkipped(false)
    setEditing(undefined)
    setKept([])
    typed.current.clear()
  }, [interviewId, record])

  const finish = useCallback(() => {
    free.current = true
    forgetBeforeBuild(client, workspace)
    void navigate({ to: '/w/$workspaceId/requirements', params: { workspaceId: workspace }, replace: true })
  }, [client, navigate, workspace])

  // A saved interview can already be built. That shows only in its Build read,
  // which needs the rights to build.
  const resumed = interviewId && record?.id === interviewId ? record.id : undefined
  useEffect(() => {
    if (!resumed || !canBuild) return
    const controller = new AbortController()
    fetchInterviewBuild(workspace, resumed, controller.signal).then(
      (result) => {
        if (!controller.signal.aborted && result.status === 'built') finish()
      },
      // The review step reads this again and shows its failure there.
      () => {},
    )
    return () => controller.abort()
  }, [canBuild, finish, resumed, workspace])

  const live = useRef(false)
  live.current = unsaved.length > 0 || saving
  // Stable callbacks read the live state, so the router keeps one blocker.
  const shouldBlockFn = useCallback<ShouldBlockFn>(({ current, next }) => {
    if (free.current || !live.current) return false
    if (current.pathname !== next.pathname) return true
    const from = (current.search as StartSearch).interview
    return from !== undefined && from !== (next.search as StartSearch).interview
  }, [])
  const enableBeforeUnload = useCallback(() => !free.current && live.current, [])
  const blocker = useBlocker({ shouldBlockFn, enableBeforeUnload, withResolver: true })

  const leave = useCallback(() => {
    free.current = true
    void navigate({ to: '/w/$workspaceId/requirements', params: { workspaceId: workspace } })
  }, [navigate, workspace])

  const commit = async (next: InterviewState, label: string, text: string) => {
    setStatus('')
    const saved = await draft.save(next, { label, text })
    if (saved) {
      setStatus(`Saved. The outline has ${outlineCounts(saved.state)}.`)
      if (leaving.current) leave()
    }
    leaving.current = false
    return Boolean(saved)
  }

  const built = problem?.kind === 'built'
  const busy: Busy = saving ? 'saving' : draft.loading || problem?.kind === 'conflict' || built ? 'locked' : false

  const saveAndLeave = () => {
    const form = step.current?.querySelector('form')
    // The step's own form saves its answer. Text in the outline has its own Save.
    if (!busy && !outlineText && unsaved.length > 0 && form) {
      leaving.current = true
      form.requestSubmit()
      return
    }
    void navigate({ to: '/w/$workspaceId/requirements', params: { workspaceId: workspace } })
  }

  // An open form holds the item as it was. It closes before the draft changes
  // under it, or its save would erase the newer text.
  const closeForms = () => {
    setEditing(undefined)
    setGeneration((count) => count + 1)
  }
  const commitStep = async (next: InterviewState, label: string, text: string) => {
    const saved = await commit(next, label, text)
    if (saved) setEditing(undefined)
    return saved
  }

  const showLatest = async () => {
    const lost = problem ? [problem.entry, ...unsaved.filter((item) => item.text !== problem.entry.text)] : []
    const latest = await draft.reload()
    if (!latest) return
    draft.clearProblem()
    setKept(lost.filter((item) => item.text))
    setRevisit(undefined)
    typed.current.clear()
    closeForms()
  }

  const loadedId = record?.id
  const loadFailed = Boolean(interviewId) && !record && draft.loadError
  if (interviewId && !record) {
    return (
      <div className="flex h-full flex-col">
        <TopBar>
          <LeaveLink />
        </TopBar>
        {loadFailed ? (
          <ErrorState
            title="This interview did not open"
            error={draft.loadError}
            onRetry={() => void draft.load(interviewId)}
            retrying={draft.loading}
          />
        ) : (
          <div
            role="status"
            aria-label="Loading the interview"
            className="mx-auto w-full max-w-xl space-y-3 px-4 pt-16"
          >
            <Skeleton className="h-8" />
            <Skeleton className="h-32" />
          </div>
        )}
      </div>
    )
  }

  const state = record?.state ?? emptyInterview(kind)
  const mode = state.proposed_mode
  const openEditor = (next: Editing) => {
    setView('interview')
    setEditing(next)
    setOutlineOpen(true)
  }

  const header = (
    <TopBar>
      {record && (
        <Button
          variant="ghost"
          className="h-9"
          disabled={Boolean(busy) || view === 'mode'}
          onClick={() => {
            setView('mode')
            setOutlineOpen(false)
          }}
        >
          <SlidersHorizontal />
          <span className="max-sm:sr-only">Decision mode:</span> {mode ? modeLabels[mode.mode] : 'Not set'}
        </Button>
      )}
      {!record && <LeaveLink>{area ? 'Go to the board' : 'Skip Start'}</LeaveLink>}
      {(record || unsaved.length > 0) && (
        <Button variant="secondary" className="h-9" disabled={busy === 'saving'} onClick={saveAndLeave}>
          Save and leave
        </Button>
      )}
    </TopBar>
  )

  const notices = (
    <>
      {problem && (
        <SaveNotice
          problem={problem}
          loading={draft.loading}
          loadError={draft.loadError}
          onLatest={showLatest}
          onOpen={finish}
        />
      )}
      {!problem && draft.loadError && record && (
        <p role="alert" className="rounded-lg bg-failure-soft px-4 py-3 text-sm text-failure">
          The latest draft did not load. {draft.loadError}
        </p>
      )}
      {kept.length > 0 && (
        <section
          aria-label="Text that was not saved"
          className="rounded-lg border border-attention/40 bg-attention-soft px-4 py-3 text-sm"
        >
          <p className="font-medium">This is the latest draft. Your change is not in it.</p>
          <p className="mt-1 text-muted">Compare the two, and enter your change again if you still want it.</p>
          <dl className="mt-2 space-y-2">
            {kept.map((item) => (
              <div key={item.label}>
                <dt className="text-xs font-medium text-muted">{item.label}</dt>
                <dd className="whitespace-pre-wrap wrap-anywhere">{item.text}</dd>
              </div>
            ))}
          </dl>
          <Button variant="secondary" size="sm" className="mt-3" onClick={() => setKept([])}>
            I do not need this text
          </Button>
        </section>
      )}
    </>
  )

  const leaveDialog = blocker.status === 'blocked' && (
    <Dialog onClose={blocker.reset} label="Leave without your text?">
      <div className="space-y-4 px-5 py-4">
        <h2 className="text-base font-semibold tracking-tight">Leave without your text?</h2>
        <p className="text-sm text-muted">
          {saving
            ? 'Conveyor did not confirm your last change yet.'
            : 'You entered text that is not saved. The rest of the draft is saved.'}
        </p>
        <div className="flex justify-end gap-2 border-t border-border pt-4">
          <Button variant="ghost" onClick={blocker.proceed}>
            Leave without it
          </Button>
          <Button onClick={blocker.reset}>Stay here</Button>
        </div>
      </div>
    </Dialog>
  )

  if (view === 'review' && record) {
    return (
      <div className="flex h-full flex-col">
        {header}
        <BuildReview
          workspace={workspace}
          record={record}
          saving={saving}
          notices={notices}
          onBack={() => setView('interview')}
          onEdit={openEditor}
          onRepository={(repository) => void commit({ ...record.state, repository }, 'Repository', repository)}
          onReload={draft.reload}
          onBuilt={finish}
          onAccessRefused={onAccessRefused}
        />
        {leaveDialog}
      </div>
    )
  }

  return (
    <div className="flex h-full flex-col">
      {header}
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto grid max-w-6xl gap-x-16 gap-y-8 px-4 py-8 sm:px-6 lg:grid-cols-2 lg:py-14">
          <div ref={step} className={cn('min-w-0 space-y-6', outlineOpen && 'max-lg:hidden')}>
            {notices}
            {outlineText && (
              <p role="status" className="rounded-lg bg-attention-soft px-4 py-3 text-sm">
                Save or cancel your change in the outline first.
              </p>
            )}
            <Step
              key={generation}
              draft={draft}
              typed={typed.current}
              record={record}
              state={state}
              kind={kind}
              area={Boolean(area)}
              busy={busy || (outlineText && 'locked')}
              canBuild={canBuild}
              view={view}
              revisit={revisit}
              modeSkipped={modeSkipped}
              blocked={unsaved.length > 0}
              onKind={setKind}
              onView={setView}
              onRevisit={setRevisit}
              onModeSkipped={() => setModeSkipped(true)}
              commit={commitStep}
              onRefresh={async () => {
                if (await draft.reload()) closeForms()
              }}
            />
          </div>
          <section
            id="start-outline"
            aria-label="Your outline"
            className={cn('min-w-0', !outlineOpen && 'max-lg:hidden')}
          >
            <div className="mb-4 flex flex-wrap items-baseline justify-between gap-x-3">
              <h2 className="text-lg font-semibold tracking-tight">Your outline</h2>
              <p className="text-sm text-muted">
                {saving
                  ? 'Saving'
                  : problem
                    ? 'Your last change is not saved'
                    : record
                      ? 'Saved'
                      : 'Nothing is saved yet'}
              </p>
            </div>
            {outlineOpen && problem && <div className="mb-4 lg:hidden">{notices}</div>}
            <DraftOutline
              key={`${loadedId}/${generation}`}
              record={record}
              busy={busy}
              editing={editing}
              onEdit={setEditing}
              onSave={commit}
              onRevisit={(id) => {
                setRevisit(id)
                setView('interview')
                setOutlineOpen(false)
              }}
            />
          </section>
        </div>
      </div>
      <p role="status" className="sr-only">
        {status}
      </p>
      <button
        type="button"
        aria-expanded={outlineOpen}
        aria-controls="start-outline"
        className="flex min-h-14 shrink-0 items-center justify-between gap-3 border-t border-border bg-card px-4 text-left lg:hidden"
        onClick={() => setOutlineOpen(!outlineOpen)}
      >
        <span className="min-w-0">
          <span className="block text-sm font-medium">{outlineOpen ? 'Back to the question' : 'Your outline'}</span>
          <span className="block text-xs text-muted">{outlineCounts(state)}</span>
        </span>
        <ChevronUp className={cn('size-4 text-muted', outlineOpen && 'rotate-180')} />
      </button>
      {leaveDialog}
    </div>
  )
}

function SaveNotice({
  problem,
  loading,
  loadError,
  onLatest,
  onOpen,
}: {
  problem: SaveProblem
  loading: boolean
  loadError: string | undefined
  onLatest: () => void
  onOpen: () => void
}) {
  return (
    <div role="alert" className="rounded-lg bg-failure-soft px-4 py-3 text-sm">
      <p className="font-medium text-failure">Conveyor did not save your change.</p>
      <p className="mt-1">{problem.message}</p>
      {problem.kind === 'failed' && <p className="mt-1 text-muted">Your text is still here. Save it again.</p>}
      {problem.kind === 'conflict' && (
        <>
          {loadError && <p className="mt-1 text-failure">The latest draft did not load. {loadError}</p>}
          <Button variant="secondary" className="mt-3" disabled={loading} onClick={onLatest}>
            {loading ? 'Loading' : 'Show the latest draft'}
          </Button>
        </>
      )}
      {problem.kind === 'built' && (
        <Button variant="secondary" className="mt-3" onClick={onOpen}>
          Open Requirements
        </Button>
      )}
    </div>
  )
}

/** The one thing that the page asks now. The saved draft decides it, not a count of steps. */
function Step({
  draft,
  typed,
  record,
  state,
  kind,
  area,
  busy,
  canBuild,
  view,
  revisit,
  modeSkipped,
  blocked,
  onKind,
  onView,
  onRevisit,
  onModeSkipped,
  commit,
  onRefresh,
}: {
  draft: InterviewDraft
  typed: TypedAnswers
  record: InterviewRecord | undefined
  state: InterviewState
  kind: InterviewProjectKind
  area: boolean
  busy: Busy
  canBuild: boolean
  view: View
  revisit: string | undefined
  modeSkipped: boolean
  blocked: boolean
  onKind: (kind: InterviewProjectKind) => void
  onView: (view: View) => void
  onRevisit: (id: string | undefined) => void
  onModeSkipped: () => void
  commit: (next: InterviewState, label: string, text: string) => Promise<boolean>
  onRefresh: () => void
}) {
  if (!record) {
    return (
      <>
        {!area && (
          <fieldset className="min-w-0 border-0 p-0">
            <legend className="mb-2 text-sm text-muted">Where do you start from?</legend>
            <div className="flex flex-wrap gap-2">
              {(
                [
                  ['new', 'From nothing'],
                  ['existing', 'From code I have'],
                ] as const
              ).map(([value, label]) => (
                <label
                  key={value}
                  className="flex min-h-10 cursor-pointer items-center gap-2 rounded-md border border-border bg-card px-3 text-sm has-checked:border-primary has-checked:bg-primary-soft"
                >
                  <input
                    type="radio"
                    name="start-kind"
                    className="accent-primary"
                    disabled={Boolean(busy)}
                    checked={kind === value}
                    onChange={() => onKind(value)}
                  />
                  {label}
                </label>
              ))}
            </div>
          </fieldset>
        )}
        {kind === 'new' ? (
          <QuestionPanel
            question={goalQuestion('new')}
            typed={typed}
            busy={busy}
            onAnswer={async (input, text) => {
              const first = answerQuestion(emptyInterview('new'), goalQuestion('new'), input)
              if (await commit(first, 'Your answer', text)) typed.clear()
            }}
          />
        ) : (
          <div className="space-y-6">
            <StepHeading hint="Your agent reads this code first and writes down what it does now. Then you say what must stay.">
              Which code do you start from?
            </StepHeading>
            <RepositoryField
              value=""
              busy={busy}
              action="Start"
              onChoose={(repository) => void commit(emptyInterview('existing', repository), 'Repository', repository)}
            />
          </div>
        )}
        <div className="flex items-center gap-2 text-sm text-muted">
          <ResumeInterviews label="Open a saved interview" />
        </div>
      </>
    )
  }

  if (view === 'mode') {
    return (
      <ModeDial
        proposal={state.proposed_mode}
        scope={modeScope(state)}
        busy={busy}
        onSave={async (mode) => {
          if (await commit(proposeMode(state, mode), 'Decision mode', modeLabels[mode])) onView('interview')
        }}
        onSkip={() => {
          if (!state.proposed_mode) onModeSkipped()
          onView('interview')
        }}
      />
    )
  }

  const again = state.questions.find((item) => item.id === revisit)
  const question = again ?? currentQuestion(state)
  const history = state.questions.filter((item) => item.status !== 'pending' && item.id !== question?.id)
  const lastAnswer = history.at(-1)
  const inspection = state.project_kind === 'existing' && state.existing_behavior.trim() && (
    <details open={state.requirements.length === 0} className="rounded-lg border border-border bg-card px-4 py-3">
      <summary className="cursor-pointer text-sm font-medium">What the project does now</summary>
      <p className="mt-2 text-sm whitespace-pre-wrap text-muted wrap-anywhere">{state.existing_behavior}</p>
    </details>
  )
  const handoff = (
    <Handoff record={record} loading={draft.loading} blocked={blocked || Boolean(busy)} onRefresh={onRefresh} />
  )
  const reviewButton = canBuild ? (
    <Button
      variant="secondary"
      className="h-10"
      disabled={Boolean(busy) || blocked || state.requirements.length === 0}
      onClick={() => onView('review')}
    >
      Review and build
    </Button>
  ) : (
    <p className="text-sm text-muted">
      A person who can confirm documents and create tasks must do the Build. Your draft is saved for them.
    </p>
  )
  const historyList = history.length > 0 && (
    <details>
      <summary className="cursor-pointer text-sm font-medium text-muted">Your answers ({history.length})</summary>
      <ul className="mt-2 divide-y divide-border">
        {history.map((item) => (
          <li key={item.id} className="flex items-start justify-between gap-3 py-2 text-sm">
            <div className="min-w-0">
              <p className="text-muted wrap-anywhere">{item.text}</p>
              <p className="whitespace-pre-wrap wrap-anywhere">
                {item.status === 'skipped' ? 'Skipped, so not decided yet' : answerText(item)}
              </p>
            </div>
            <Button
              variant="ghost"
              size="sm"
              disabled={Boolean(busy)}
              aria-label={`Change your answer: ${item.text}`}
              onClick={() => onRevisit(item.id)}
            >
              Change
            </Button>
          </li>
        ))}
      </ul>
    </details>
  )

  if (question) {
    return (
      <>
        <QuestionPanel
          key={question.id}
          question={question}
          typed={typed}
          before={inspection}
          busy={busy}
          onBack={again ? () => onRevisit(undefined) : lastAnswer ? () => onRevisit(lastAnswer.id) : undefined}
          onAnswer={async (input, text) => {
            if (!(await commit(answerQuestion(state, question, input), 'Your answer', text))) return
            typed.delete(question.id)
            onRevisit(undefined)
          }}
        />
        {historyList}
        <details>
          <summary className="cursor-pointer text-sm font-medium text-muted">Continue with your agent</summary>
          <div className="mt-3">{handoff}</div>
        </details>
        {state.requirements.length > 0 && <div className="border-t border-border pt-4">{reviewButton}</div>}
      </>
    )
  }

  if (state.project_kind === 'existing' && !state.existing_behavior.trim()) {
    return (
      <>
        <StepHeading hint="This page cannot read code. Your agent reads it and saves a short summary to this draft.">
          Let your agent read {state.repository || 'the code'} first
        </StepHeading>
        {handoff}
        {historyList}
        {state.requirements.length > 0 && <div className="border-t border-border pt-4">{reviewButton}</div>}
      </>
    )
  }

  if (!state.proposed_mode && !modeSkipped) {
    return (
      <>
        {inspection}
        <ModeDial
          proposal={null}
          scope={modeScope(state)}
          busy={busy}
          onSave={(mode) => void commit(proposeMode(state, mode), 'Decision mode', modeLabels[mode])}
          onSkip={onModeSkipped}
        />
        {historyList}
      </>
    )
  }

  const aside = setAsideCount(state)
  return (
    <>
      {inspection}
      <StepHeading
        hint={
          state.proposed_mode
            ? `Decision mode: ${modeLabels[state.proposed_mode.mode]}, for ${scopeText(state.proposed_mode.scope)}.`
            : 'No decision mode is proposed, so the workspace mode stays.'
        }
      >
        What do you want to do next?
      </StepHeading>
      {aside > 0 && (
        <p className="text-sm text-muted">
          {counted(aside, 'question')} {aside === 1 ? 'waits' : 'wait'} for your agent, which checks the decision mode
          first.
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button
          className="h-10"
          disabled={Boolean(busy)}
          onClick={() => void commit(addBehaviorQuestion(state), 'Next question', '')}
        >
          Add something people can do
        </Button>
        {reviewButton}
      </div>
      <div className="space-y-2">
        <h2 className="text-base font-semibold">Or continue with your agent</h2>
        {handoff}
      </div>
      {historyList}
    </>
  )
}
