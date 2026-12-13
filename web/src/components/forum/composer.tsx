import { useQueryClient } from '@tanstack/react-query'
import { type FormEvent, type ReactNode, useId, useRef, useState } from 'react'
import {
  bodyProblem,
  createForumThread,
  type ForumRefusal,
  forumBounds,
  forumKeys,
  forumRefusal,
  isCurrentForumScope,
  titleProblem,
  utf8Bytes,
} from '../../lib/forum'
import type { ForumSubforum, ForumThread } from '../../lib/types'
import { useForumAccess } from '../../pages/forum'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Input, Select } from '../ui/input'
import { MentionTextarea } from './mention-panel'
import type { Rosters } from './thread-detail'

// A labelled form control: the label names the control by its ID.
export function Field({
  label,
  className,
  children,
}: {
  label: string
  className?: string
  children: (id: string) => ReactNode
}) {
  const id = useId()
  return (
    <div className={className ?? 'space-y-1 text-sm'}>
      <label htmlFor={id} className="block font-medium">
        {label}
      </label>
      {children(id)}
    </div>
  )
}

// A refusal as the server stated it: its message, then every field message
// with the field it names (component-forum v2, State and failure).
export function RefusalNote({ refusal }: { refusal?: ForumRefusal }) {
  if (!refusal) return null
  return (
    <div role="alert" className="space-y-1 text-sm text-failure">
      <p className="[overflow-wrap:anywhere]">{refusal.message}</p>
      {refusal.fields.length > 0 && (
        <ul className="list-disc space-y-0.5 pl-5 text-xs">
          {refusal.fields.map((field) => (
            <li key={`${field.field}:${field.message}`} className="[overflow-wrap:anywhere]">
              <span className="font-mono">{field.field}</span>: {field.message}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

function ByteBudget({ text, maxBytes }: { text: string; maxBytes: number }) {
  const left = maxBytes - utf8Bytes(text)
  return (
    <span className={left < 0 ? 'text-failure' : 'text-faint'} aria-live="polite">
      {left < 0 ? `${-left} bytes over the limit` : `${left} bytes left`}
    </span>
  )
}

// One reply or comment box. The draft is the caller's state, so a refetch or
// a moved box keeps it; nothing stores it in the browser. A send freezes the
// box until the answer arrives, and a refusal returns the text unchanged with
// the reason (plan "Composer state").
export function Composer({
  label,
  maxBytes,
  rosters,
  submitLabel,
  value,
  onChange,
  onSubmit,
  onCancel,
  autoFocus,
  blocked,
}: {
  label: string
  maxBytes: number
  rosters: Rosters
  submitLabel: string
  value: string
  onChange: (next: string) => void
  onSubmit: (body: string) => Promise<unknown>
  onCancel?: () => void
  autoFocus?: boolean
  // Why the box cannot send now, such as a reply whose parent left.
  blocked?: string
}) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  const id = useId()
  const [busy, setBusy] = useState(false)
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const inFlight = useRef(false)
  const problem = value ? bodyProblem(value, maxBytes) : ''
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    // The act is checked against the caller's access at the moment of sending.
    if (inFlight.current || blocked || !access.participate || bodyProblem(value, maxBytes)) return
    inFlight.current = true
    setBusy(true)
    setRefusal(undefined)
    try {
      await onSubmit(value)
    } catch (error) {
      if (!isCurrentForumScope(queryClient, access.scope)) return
      access.refused(error)
      setRefusal(forumRefusal(error, { write: true }))
      document.getElementById(id)?.focus()
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }
  return (
    <form onSubmit={submit} className="min-w-0 space-y-2" aria-label={label}>
      <label htmlFor={id} className="sr-only">
        {label}
      </label>
      <MentionTextarea
        id={id}
        value={value}
        onChange={onChange}
        members={rosters.members}
        agents={rosters.agents}
        readOnly={busy}
        autoFocus={autoFocus}
        placeholder="Write your text. Type @ to mention a person or an agent."
        aria-invalid={problem ? true : undefined}
        className="min-h-24"
      />
      <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs">
        <ByteBudget text={value} maxBytes={maxBytes} />
        {problem && value.trim() && <span className="text-failure">{problem}</span>}
        <span className="ml-auto flex flex-wrap gap-2">
          {onCancel && (
            <Button type="button" variant="ghost" size="sm" disabled={busy} onClick={onCancel}>
              Cancel
            </Button>
          )}
          <Button type="submit" size="sm" disabled={busy || Boolean(blocked) || Boolean(bodyProblem(value, maxBytes))}>
            {busy ? 'Posting…' : submitLabel}
          </Button>
        </span>
      </div>
      {blocked && <p className="text-xs text-muted">{blocked}</p>}
      <RefusalNote refusal={refusal} />
    </form>
  )
}

// Starts a thread in an active sub-forum. A thread copies its sub-forum's
// people-only setting unless the writer changes it here (component-forum
// invariant 11).
export function NewThreadDialog({
  subforums,
  defaultSubforumId,
  rosters,
  onClose,
  onCreated,
}: {
  subforums: ForumSubforum[]
  defaultSubforumId?: string
  rosters: Rosters
  onClose: () => void
  onCreated: (thread: ForumThread) => void
}) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  const [subforumId, setSubforumId] = useState(
    subforums.some((item) => item.id === defaultSubforumId) ? (defaultSubforumId as string) : (subforums[0]?.id ?? ''),
  )
  const [title, setTitle] = useState('')
  const [body, setBody] = useState('')
  const [humansOnly, setHumansOnly] = useState<boolean | undefined>(undefined)
  const [busy, setBusy] = useState(false)
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const inFlight = useRef(false)
  const subforum = subforums.find((item) => item.id === subforumId)
  const peopleOnly = humansOnly ?? subforum?.humans_only ?? false
  const titleIssue = titleProblem(title)
  const bodyIssue = bodyProblem(body, forumBounds.threadBodyBytes)
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (inFlight.current || !access.participate || !subforum || titleIssue || bodyIssue) return
    inFlight.current = true
    setBusy(true)
    setRefusal(undefined)
    try {
      const thread = await createForumThread(access.scope.workspace, {
        subforum_id: subforum.id,
        title: title.trim(),
        body,
        ...(humansOnly === undefined ? {} : { humans_only: humansOnly }),
      })
      if (!isCurrentForumScope(queryClient, access.scope)) return
      onCreated(thread)
    } catch (error) {
      if (!isCurrentForumScope(queryClient, access.scope)) return
      access.refused(error)
      const next = forumRefusal(error, { write: true })
      setRefusal(next)
      // A sub-forum that left the rail since it loaded: read the rail again.
      if (next.code === 'subforum_archived' || next.fields.some((field) => field.field === 'subforum_id')) {
        void queryClient.invalidateQueries({ queryKey: forumKeys.subforums(access.scope) })
      }
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }
  return (
    <Dialog label="New thread" onClose={busy ? () => {} : onClose} className="max-w-xl">
      <form onSubmit={submit} className="space-y-3 p-5">
        <h2 className="text-base font-semibold">New thread</h2>
        <Field label="Sub-forum">
          {(id) => (
            <Select id={id} value={subforumId} onChange={(event) => setSubforumId(event.target.value)} disabled={busy}>
              {subforums.map((item) => (
                <option key={item.id} value={item.id}>
                  {item.name}
                </option>
              ))}
            </Select>
          )}
        </Field>
        <Field label="Title">
          {(id) => (
            <>
              <Input id={id} value={title} readOnly={busy} onChange={(event) => setTitle(event.target.value)} />
              {title && titleIssue && <span className="text-xs text-failure">{titleIssue}</span>}
            </>
          )}
        </Field>
        <div className="space-y-1 text-sm">
          <label htmlFor="forum-new-thread-body" className="font-medium">
            Text
          </label>
          <MentionTextarea
            id="forum-new-thread-body"
            value={body}
            onChange={setBody}
            members={rosters.members}
            agents={rosters.agents}
            readOnly={busy}
            placeholder="Type @ to mention a person or an agent."
            className="min-h-32"
          />
          <div className="flex flex-wrap gap-2 text-xs">
            <ByteBudget text={body} maxBytes={forumBounds.threadBodyBytes} />
            {body.trim() && bodyIssue && <span className="text-failure">{bodyIssue}</span>}
          </div>
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={peopleOnly}
            disabled={busy}
            onChange={(event) => setHumansOnly(event.target.checked)}
          />
          Only people can post in this thread
        </label>
        <RefusalNote refusal={refusal} />
        <div className="flex justify-end gap-2">
          <Button type="button" variant="ghost" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" disabled={busy || !subforum || Boolean(titleIssue) || Boolean(bodyIssue)}>
            {busy ? 'Posting…' : 'Post thread'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
