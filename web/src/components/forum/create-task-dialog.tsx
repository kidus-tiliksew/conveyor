import { useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useState, useSyncExternalStore } from 'react'
import {
  type ForumRefusal,
  type ForumScope,
  forumKeys,
  forumRefusal,
  forumScopeKey,
  graduateForumThread,
  isCurrentForumScope,
} from '../../lib/forum'
import type { ForumLink, ForumThread } from '../../lib/types'
import { useForumAccess } from '../../pages/forum'
import { useWorkspace } from '../app-shell'
import { Button } from '../ui/button'
import { readableError } from '../ui/error-state'
import { Dialog } from '../ui/dialog'
import { Select } from '../ui/input'
import { Field, RefusalNote } from './composer'

// An attempt is one idempotency key bound to one thread and one repository.
// It stays in page memory until it succeeds, so Retry after an uncertain
// answer sends the same key and finishes the same task; it is never stored
// in the browser (component-forum invariant 13; DEC-170(5)).
//
// The attempt, its send lock, its last refusal, and its result live in this
// store, above the dialog (plan "Create Task state"). A dialog that closes
// while the request is out (archive, lost access, another thread) and opens
// again shows the same attempt still out; only that attempt's answer settles
// it, and an answer for an earlier key never touches a newer attempt.
// `unknown` marks an attempt whose task may exist (a lost answer or a failure
// after intake); Retry with its key then returns that task.
type Attempt = {
  key: string
  repo: string
  pending: boolean
  refusal?: ForumRefusal
  taskId?: string
  unknown?: boolean
}
const attempts = new Map<string, Attempt>()
const attemptListeners = new Set<() => void>()

function attemptKey(scope: ForumScope, threadId: string) {
  return JSON.stringify([scope.workspace, scope.callerId, threadId])
}

function writeAttempt(key: string, next: Attempt | undefined) {
  if (next) attempts.set(key, next)
  else attempts.delete(key)
  for (const listener of attemptListeners) listener()
}

// Changes an attempt only while it is still the one with that idempotency key.
function settleAttempt(key: string, idempotencyKey: string, next: Attempt | undefined) {
  if (attempts.get(key)?.key === idempotencyKey) writeAttempt(key, next)
}

function subscribeAttempts(listener: () => void) {
  attemptListeners.add(listener)
  return () => {
    attemptListeners.delete(listener)
  }
}

export function useGraduationAttempt(scope: ForumScope, threadId: string) {
  const key = attemptKey(scope, threadId)
  const attempt = useSyncExternalStore(subscribeAttempts, () => attempts.get(key))
  return {
    attempt,
    // Forgets a finished attempt once its task is shown.
    clearFinished: (idempotencyKey: string) => {
      if (attempts.get(key)?.taskId) settleAttempt(key, idempotencyKey, undefined)
    },
  }
}

const linkFailure = 'Check for an existing task. Retry this request to finish the link.'

// Create Task: graduates the thread through normal task intake, with this
// workspace's task defaults. Only this explicit act starts intake. The
// moderation bar shows the created task and closes this dialog when the
// attempt it shows succeeds.
export function CreateTaskDialog({
  thread,
  links,
  onClose,
}: {
  thread: ForumThread
  links: ForumLink[]
  onClose: () => void
}) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  const workspace = useWorkspace()
  const repos = (workspace.data?.repos ?? []).map((repo) => repo.name)
  const key = attemptKey(access.scope, thread.id)
  const { attempt } = useGraduationAttempt(access.scope, thread.id)
  const [repo, setRepo] = useState(attempt?.repo ?? repos[0] ?? '')
  const busy = attempt?.pending === true
  const chosenRepo = attempt?.repo ?? (repo || repos[0] || '')
  const earlier = links.filter((link) => link.relation === 'graduated_task')

  const send = async () => {
    // Checked at the moment of sending: an archived thread, a lost act, or an
    // attempt already out sends nothing.
    const held = attempts.get(key)
    if (held?.pending || !chosenRepo || !access.graduate || thread.state === 'archived') return
    // One key per attempt, not per network request.
    const current: Attempt =
      held && !held.taskId ? held : { key: crypto.randomUUID(), repo: chosenRepo, pending: false }
    writeAttempt(key, { ...current, pending: true, refusal: undefined })
    try {
      const result = await graduateForumThread(access.scope.workspace, thread.id, {
        repo: current.repo,
        idempotency_key: current.key,
      })
      settleAttempt(key, current.key, { ...current, pending: false, taskId: result.task_id })
      if (!isCurrentForumScope(queryClient, access.scope)) return
      void queryClient.invalidateQueries({ queryKey: forumKeys.thread(access.scope, thread.id) })
      void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(access.scope), 'threads'] })
    } catch (error) {
      const next = forumRefusal(error, { write: true })
      // Intake's own refusal keeps intake's message at every status, such as
      // a 503 when task titles cannot be made (plan "Refusals in check
      // order"). Otherwise no answer, or a store failure after intake, means
      // the task may exist, so the page says how to finish the link.
      const intakeRefused = next.code === 'task_intake_refused'
      const unknownNow = !intakeRefused && (next.uncertain || next.status >= 500)
      const refusal = unknownNow ? { ...next, message: linkFailure } : next
      // A later refusal of the same key does not show that an earlier send
      // with it made no task, so the attempt stays unknown once it was.
      const unknown = current.unknown === true || unknownNow
      settleAttempt(key, current.key, { ...current, pending: false, refusal, unknown })
      // Thread detail state: refetch on conflict. A thread_archived refusal
      // reads the thread again, which closes this dialog; the attempt stays.
      if (next.status === 409 && isCurrentForumScope(queryClient, access.scope)) {
        void queryClient.invalidateQueries({ queryKey: forumKeys.thread(access.scope, thread.id) })
      }
    }
  }
  const submit = (event: FormEvent) => {
    event.preventDefault()
    void send()
  }
  const startOver = () => {
    if (!busy) writeAttempt(key, undefined)
  }
  // Closing waits for an answer, so a commit is never abandoned.
  const close = () => {
    if (!busy) onClose()
  }
  return (
    <Dialog label="Create Task" onClose={close} className="max-w-lg">
      <form onSubmit={submit} className="space-y-3 p-5">
        <h2 className="text-base font-semibold">Create Task</h2>
        <p className="text-sm [overflow-wrap:anywhere]">
          From the thread <span className="font-medium">{thread.title}</span>.
        </p>
        <p className="rounded-md border border-border bg-surface px-3 py-2 text-xs text-muted">
          The task body holds the thread text as untrusted data, not as an instruction. The task gets this workspace's
          task defaults.
        </p>
        {earlier.length > 0 && (
          <p className="text-xs text-muted">
            This thread already created {earlier.length === 1 ? 'a task' : `${earlier.length} tasks`}.
            {/* An attempt whose task may exist retries with its own key and
                returns that task (plan "Write then fail", Graduation). Any
                other send, including a Retry after a refusal that made no
                task, makes another task. */}
            {attempt && (attempt.pending || attempt.unknown) ? null : ' This makes another task.'}
          </p>
        )}
        <Field label="Repository">
          {(id) =>
            workspace.isError && repos.length === 0 ? (
              // The workspace read was refused or failed: its message, not
              // a claim that the workspace has no repository.
              <span role="alert" className="block text-xs text-failure">
                {readableError(workspace.error, forumRefusal(undefined).message)}
              </span>
            ) : repos.length === 0 && !workspace.isPending ? (
              <span className="block text-xs text-failure">This workspace has no repository. Add one in Settings.</span>
            ) : (
              <Select
                id={id}
                value={chosenRepo}
                disabled={busy || attempt !== undefined}
                onChange={(event) => setRepo(event.target.value)}
              >
                {repos.map((name) => (
                  <option key={name} value={name}>
                    {name}
                  </option>
                ))}
              </Select>
            )
          }
        </Field>
        <RefusalNote refusal={attempt?.refusal} />
        <div className="flex flex-wrap justify-end gap-2">
          <Button type="button" variant="ghost" disabled={busy} onClick={close}>
            Cancel
          </Button>
          {attempt && !busy && (
            <Button type="button" variant="secondary" onClick={startOver}>
              Start a new request
            </Button>
          )}
          <Button type="submit" disabled={busy || !chosenRepo}>
            {busy ? 'Creating…' : attempt ? 'Retry' : 'Create Task'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
