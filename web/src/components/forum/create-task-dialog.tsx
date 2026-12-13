import { useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useRef, useState } from 'react'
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
import { Dialog } from '../ui/dialog'
import { Select } from '../ui/input'
import { Field, RefusalNote } from './composer'

// An attempt is one idempotency key bound to one thread and one repository.
// It stays in page memory until it succeeds, so Retry after an uncertain
// answer sends the same key and finishes the same task; it is never stored
// in the browser (component-forum invariant 13; DEC-170(5)).
type Attempt = { key: string; repo: string }
const attempts = new Map<string, Attempt>()

function attemptKey(scope: ForumScope, threadId: string) {
  return JSON.stringify([scope.workspace, scope.callerId, threadId])
}

const linkFailure = 'Check for an existing task. Retry this request to finish the link.'

// Create Task: graduates the thread through normal task intake, with this
// workspace's task defaults. Only this explicit act starts intake.
export function CreateTaskDialog({
  thread,
  links,
  onClose,
  onCreated,
}: {
  thread: ForumThread
  links: ForumLink[]
  onClose: () => void
  onCreated: (taskId: string) => void
}) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  const workspace = useWorkspace()
  const repos = (workspace.data?.repos ?? []).map((repo) => repo.name)
  const retained = attempts.get(attemptKey(access.scope, thread.id))
  const [repo, setRepo] = useState(retained?.repo ?? repos[0] ?? '')
  const [attempt, setAttempt] = useState<Attempt | undefined>(retained)
  const [busy, setBusy] = useState(false)
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const inFlight = useRef(false)
  const chosenRepo = attempt?.repo ?? (repo || repos[0] || '')
  const earlier = links.filter((link) => link.relation === 'graduated_task')

  const send = async () => {
    // Checked at the moment of sending: an archived thread or a lost act sends nothing.
    if (inFlight.current || !chosenRepo || !access.graduate || thread.state === 'archived') return
    // One key per attempt, not per network request.
    const current = attempt ?? { key: crypto.randomUUID(), repo: chosenRepo }
    attempts.set(attemptKey(access.scope, thread.id), current)
    setAttempt(current)
    inFlight.current = true
    setBusy(true)
    setRefusal(undefined)
    try {
      const result = await graduateForumThread(access.scope.workspace, thread.id, {
        repo: current.repo,
        idempotency_key: current.key,
      })
      attempts.delete(attemptKey(access.scope, thread.id))
      if (!isCurrentForumScope(queryClient, access.scope)) return
      void queryClient.invalidateQueries({ queryKey: forumKeys.thread(access.scope, thread.id) })
      void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(access.scope), 'threads'] })
      onCreated(result.task_id)
    } catch (error) {
      if (!isCurrentForumScope(queryClient, access.scope)) return
      access.refused(error)
      const next = forumRefusal(error, { write: true })
      // No answer, or a store failure after intake: the task may exist.
      setRefusal(next.uncertain || next.status >= 500 ? { ...next, message: linkFailure } : next)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }
  const submit = (event: FormEvent) => {
    event.preventDefault()
    void send()
  }
  const startOver = () => {
    attempts.delete(attemptKey(access.scope, thread.id))
    setAttempt(undefined)
    setRefusal(undefined)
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
            This thread already created {earlier.length === 1 ? 'a task' : `${earlier.length} tasks`}. This makes
            another task.
          </p>
        )}
        <Field label="Repository">
          {(id) =>
            repos.length === 0 && !workspace.isPending ? (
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
        <RefusalNote refusal={refusal} />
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
