import { type QueryKey, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, type ReactNode, useEffect, useId, useRef, useState, useSyncExternalStore } from 'react'
import {
  bodyProblem,
  createForumThread,
  type ForumRefusal,
  forumBounds,
  forumKeys,
  forumRefusal,
  forumScopeKey,
  isCurrentForumScope,
  pageMemory,
  readAgainAfterLostAnswer,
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

// The recovery lock of one act after a lost answer: 'reading' while the page
// reads the affected data again, then 'failed' with Refresh until a read
// succeeds (lib/forum.ts readAgainAfterLostAnswer). The act sends nothing
// while it is locked.
// It also keeps the refusal that started it, so a form that closes and opens
// again while locked shows why.
type RecoveryRecord = {
  state: 'reading' | 'failed'
  refusal?: ForumRefusal
  // The refusal of the recovery read that failed, shown with Refresh.
  readRefusal?: ForumRefusal
  // The data to read again: Refresh reads the same keys.
  keys: QueryKey[]
}
const recoveries = pageMemory<RecoveryRecord>()

// A memory key keeps the lock when the view that holds it unmounts, such as
// a moderation act when the person opens another thread and returns
// (lib/forum.ts threadMemoryKey). Without one, the lock lives as long as the
// component.
export function useRecoveryLock(memoryKey?: string) {
  const queryClient = useQueryClient()
  const own = useId()
  const key = memoryKey ?? own
  useEffect(() => (memoryKey ? undefined : () => recoveries.set(own, undefined)), [memoryKey, own])
  const record = useSyncExternalStore(recoveries.subscribe, () => recoveries.get(key))
  const read = async (next?: QueryKey[], cause?: ForumRefusal) => {
    const current = recoveries.get(key)
    const keys = next ?? current?.keys ?? []
    recoveries.set(key, { state: 'reading', refusal: cause ?? current?.refusal, keys })
    const result = await readAgainAfterLostAnswer(queryClient, keys)
    const latest = recoveries.get(key)
    recoveries.set(
      key,
      result.ok ? undefined : { state: 'failed', refusal: latest?.refusal, readRefusal: result.refusal, keys },
    )
    return result.ok
  }
  return {
    state: record?.state,
    refusal: record?.refusal,
    readRefusal: record?.state === 'failed' ? record.readRefusal : undefined,
    locked: record !== undefined,
    read,
    refresh: record?.state === 'failed' ? () => void read() : undefined,
  }
}

export type RecoveryLock = ReturnType<typeof useRecoveryLock>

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
// A refusal at the place of the act. After a lost answer whose recovery
// read failed, it also offers Refresh, which reads again; the act stays
// locked until a read succeeds (lib/forum.ts readAgainAfterLostAnswer).
export function RefusalNote({
  refusal,
  onRefresh,
  refreshing,
  readRefusal,
}: {
  refusal?: ForumRefusal
  onRefresh?: () => void
  refreshing?: boolean
  // The refusal of a recovery read that failed after a lost answer.
  readRefusal?: ForumRefusal
}) {
  if (!refusal) return null
  return (
    <div role="alert" className="space-y-1 text-sm text-failure">
      <p className="[overflow-wrap:anywhere]">{refusal.message}</p>
      {onRefresh && (
        <Button type="button" variant="secondary" size="sm" disabled={refreshing} onClick={onRefresh}>
          Refresh
        </Button>
      )}
      <RefusalFields refusal={refusal} />
      {readRefusal && (
        <>
          <p className="[overflow-wrap:anywhere]">{readRefusal.message}</p>
          <RefusalFields refusal={readRefusal} />
        </>
      )}
    </div>
  )
}

// Every field and message of a refusal (plan "Refusals in check order").
export function RefusalFields({ refusal }: { refusal: ForumRefusal }) {
  if (refusal.fields.length === 0) return null
  return (
    <ul className="list-disc space-y-0.5 pl-5 text-xs">
      {refusal.fields.map((field) => (
        <li key={`${field.field}:${field.message}`} className="[overflow-wrap:anywhere]">
          <span className="font-mono">{field.field}</span>: {field.message}
        </li>
      ))}
    </ul>
  )
}

// A refused or failed read of the people and agents to mention, shown at the
// text box that offers them (plan "Refusals in check order": GET F/members
// and GET W/companions/agents; show the message near the action).
function RosterProblem({ rosters }: { rosters: Rosters }) {
  if (!rosters.problem) return null
  return (
    <p role="status" className="text-xs text-muted [overflow-wrap:anywhere]">
      {rosters.problem}
    </p>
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

// One reply or comment box. Its draft, send lock, and last refusal belong to
// the thread view (thread-detail.tsx useDrafts), so a box that unmounts and
// mounts again shows the same text and lock; nothing stores a draft in the
// browser. While a send is out the box is frozen, and a refusal returns the
// text unchanged with the reason (plan "Composer state").
export function Composer({
  label,
  maxBytes,
  rosters,
  submitLabel,
  value,
  onChange,
  busy,
  refusal,
  onSubmit,
  onCancel,
  autoFocus,
  blocked,
  onRefresh,
  readRefusal,
}: {
  label: string
  maxBytes: number
  rosters: Rosters
  submitLabel: string
  value: string
  onChange: (next: string) => void
  busy: boolean
  refusal?: ForumRefusal
  onSubmit: () => void
  onCancel?: () => void
  autoFocus?: boolean
  // Why the box cannot send now, such as a reply whose parent left.
  blocked?: string
  // Set after a lost answer whose recovery read failed: the box keeps its
  // draft, sends nothing, and offers Refresh until a read succeeds.
  onRefresh?: () => void
  readRefusal?: ForumRefusal
}) {
  const access = useForumAccess()
  const id = useId()
  const problem = value ? bodyProblem(value, maxBytes) : ''
  useEffect(() => {
    if (refusal) document.getElementById(id)?.focus()
  }, [refusal, id])
  const submit = (event: FormEvent) => {
    event.preventDefault()
    // The act is checked against the caller's access at the moment of sending.
    if (busy || onRefresh || blocked || !access.participate || bodyProblem(value, maxBytes)) return
    onSubmit()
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
            <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
              Cancel
            </Button>
          )}
          <Button
            type="submit"
            size="sm"
            disabled={busy || Boolean(onRefresh) || Boolean(blocked) || Boolean(bodyProblem(value, maxBytes))}
          >
            {busy ? 'Posting…' : submitLabel}
          </Button>
        </span>
      </div>
      {blocked && <p className="text-xs text-muted">{blocked}</p>}
      <RosterProblem rosters={rosters} />
      <RefusalNote refusal={refusal} onRefresh={onRefresh} readRefusal={readRefusal} />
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
  recovery,
  onClose,
  onCreated,
}: {
  subforums: ForumSubforum[]
  defaultSubforumId?: string
  rosters: Rosters
  // Held by the page, above this dialog: a lost answer whose recovery read
  // has not succeeded keeps Post thread locked, with its message and
  // Refresh, when the dialog closes and opens again (plan "Write then fail":
  // refresh before an explicit new send after uncertainty).
  recovery: RecoveryLock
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
  const formRef = useRef<HTMLFormElement>(null)
  const subforum = subforums.find((item) => item.id === subforumId)
  // A sub-forum that left the rail (archived elsewhere, or refused as
  // archived) is no selection: the list says so and the person chooses an
  // active one; the title and text stay.
  const selectedId = subforum ? subforum.id : ''
  const peopleOnly = humansOnly ?? subforum?.humans_only ?? false
  const titleIssue = titleProblem(title)
  const bodyIssue = bodyProblem(body, forumBounds.threadBodyBytes)
  // Composer state: "act-in-flight | refusal | Return to draft with message
  // and field focus". Focus moves to the refused field once the form is
  // editable again: the field the server names, the sub-forum for an archived
  // sub-forum, and otherwise the title.
  useEffect(() => {
    if (!refusal || busy) return
    const field =
      refusal.fields.find((item) => ['subforum_id', 'title', 'body'].includes(item.field))?.field ??
      (refusal.code === 'subforum_archived' ? 'subforum_id' : 'title')
    formRef.current?.querySelector<HTMLElement>(`[name="${field}"]`)?.focus()
  }, [refusal, busy])
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (inFlight.current || recovery.locked || !access.participate || !subforum || titleIssue || bodyIssue) return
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
      const next = forumRefusal(error, { write: true })
      setRefusal(next)
      // A sub-forum that left the rail since it loaded: read the rail again.
      if (next.code === 'subforum_archived' || next.fields.some((field) => field.field === 'subforum_id')) {
        void queryClient.invalidateQueries({ queryKey: forumKeys.subforums(access.scope) })
      }
      // A lost answer can hide a stored thread: read the list again before
      // any new send (write then fail: refresh before an explicit new send
      // after uncertainty). Post thread stays locked, with Refresh in the
      // dialog, until that read succeeds; the draft stays.
      if (next.uncertain) await recovery.read([[...forumScopeKey(access.scope), 'threads']], next)
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }
  return (
    <Dialog label="New thread" onClose={busy ? () => {} : onClose} className="max-w-xl">
      <form ref={formRef} onSubmit={submit} className="space-y-3 p-5">
        <h2 className="text-base font-semibold">New thread</h2>
        <Field label="Sub-forum">
          {(id) => (
            <Select
              id={id}
              name="subforum_id"
              value={selectedId}
              onChange={(event) => setSubforumId(event.target.value)}
              disabled={busy}
            >
              {selectedId === '' && (
                <option value="" disabled>
                  Choose a sub-forum
                </option>
              )}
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
              <Input
                id={id}
                name="title"
                value={title}
                readOnly={busy}
                onChange={(event) => setTitle(event.target.value)}
              />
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
            name="body"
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
          <RosterProblem rosters={rosters} />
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
        <RefusalNote
          refusal={refusal ?? recovery.refusal}
          onRefresh={recovery.refresh}
          refreshing={recovery.state === 'reading'}
          readRefusal={recovery.readRefusal}
        />
        <div className="flex justify-end gap-2">
          <Button type="button" variant="ghost" disabled={busy} onClick={onClose}>
            Cancel
          </Button>
          <Button
            type="submit"
            disabled={busy || recovery.locked || !subforum || Boolean(titleIssue) || Boolean(bodyIssue)}
          >
            {busy ? 'Posting…' : 'Post thread'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
