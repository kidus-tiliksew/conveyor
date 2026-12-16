import { useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Archive, CheckCircle2, ChevronRight, ClipboardCopy, FilePlus2, RotateCcw, X } from 'lucide-react'
import { type FormEvent, useEffect, useId, useLayoutEffect, useRef, useState, useSyncExternalStore } from 'react'
import {
  addForumLink,
  exportForumPlanningBrief,
  type ForumLinkGroup,
  type ForumRefusal,
  forumBounds,
  forumKeys,
  forumRefusal,
  forumScopeKey,
  isCurrentForumScope,
  linkGroups,
  linkKindLabels,
  nextForumSequence,
  pageMemory,
  removeForumLink,
  threadMemoryKey,
  updateForumThread,
  utf8Bytes,
} from '../../lib/forum'
import type { ForumLink, ForumLinkKind, ForumThread, ForumThreadState } from '../../lib/types'
import { cn } from '../../lib/utils'
import { useForumAccess } from '../../pages/forum'
import { callerIdentityQueryOptions } from '../app-shell'
import { Button } from '../ui/button'
import { Input, Select, Textarea } from '../ui/input'
import { Switch } from '../ui/switch'
import { Field, RefusalNote, useRecoveryLock } from './composer'
import { CreateTaskDialog, useGraduationAttempt } from './create-task-dialog'

// One moderation act at a time per control: it locks while in flight, shows
// the server's reason where it was taken, and on success reads the thread and
// the list again. A refresh that fails never means the save failed. After a
// lost answer to an edit the control stays busy until a read of the thread
// and the list succeeds, with Refresh while that read fails (write then
// fail: reconcile other ambiguous edits by GET first). The planning brief
// writes nothing, so its lost answer needs no such read (readAgain false).
// The send in flight and the lock are kept per caller, workspace, thread and
// act, so opening another thread and returning does not unlock the act
// (Thread detail state: lock that act; lib/forum.ts threadMemoryKey).
const actsInFlight = pageMemory<true>()

// An act of several requests can be refused after some of them were saved, so
// readOnRefusal reads the thread and the list again after any refusal.
function useAct(
  threadId: string,
  name: string,
  { readAgain = true, readOnRefusal = false }: { readAgain?: boolean; readOnRefusal?: boolean } = {},
) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  const memoryKey = threadMemoryKey(access.scope, threadId, name)
  const sending = useSyncExternalStore(actsInFlight.subscribe, () => actsInFlight.get(memoryKey)) === true
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const recovery = useRecoveryLock(memoryKey)
  // The act stays busy until done settles too, such as a clipboard write.
  const run = async <T,>(act: () => Promise<T>, threadId: string, done?: (value: T) => void | Promise<void>) => {
    if (actsInFlight.get(memoryKey) || recovery.locked) return
    actsInFlight.set(memoryKey, true)
    setRefusal(undefined)
    try {
      const value = await act()
      if (!isCurrentForumScope(queryClient, access.scope)) return
      await done?.(value)
      void queryClient.invalidateQueries({ queryKey: forumKeys.thread(access.scope, threadId) })
      void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(access.scope), 'threads'] })
    } catch (error) {
      if (!isCurrentForumScope(queryClient, access.scope)) return
      const next = forumRefusal(error, { write: true })
      setRefusal(next)
      // A conflict means the thread changed, and a lost answer leaves the
      // edit unknown: read the thread again (Thread detail state: refetch on
      // conflict; write then fail: reconcile other ambiguous edits by GET
      // first).
      if (next.uncertain && readAgain) {
        await recovery.read(
          [forumKeys.thread(access.scope, threadId), [...forumScopeKey(access.scope), 'threads']],
          next,
        )
      } else if (next.status === 409 || next.uncertain || readOnRefusal) {
        void queryClient.invalidateQueries({ queryKey: forumKeys.thread(access.scope, threadId) })
        void queryClient.invalidateQueries({ queryKey: [...forumScopeKey(access.scope), 'threads'] })
      }
    } finally {
      actsInFlight.set(memoryKey, undefined)
    }
  }
  return {
    busy: sending || recovery.locked,
    // The lock keeps the refusal that started it, so a return to the thread
    // still shows why the act is locked.
    refusal: refusal ?? recovery.refusal,
    run,
    refresh: recovery.refresh,
    readRefusal: recovery.readRefusal,
    refreshing: recovery.state === 'reading',
  }
}

// What the page knows about the link removals of one thread. It outlives the
// view, as the send lock does. `confirmed` holds the sequence number at which
// the server confirmed each removal: a thread read that was sent earlier can
// still hold that link, and a later one is the truth again. `started` holds
// one link of each target whose removal has not settled, so its refusal and
// its Refresh stay on the page when a notice takes the row away.
type LinkRemovals = { confirmed: Map<string, number>; started: Map<string, ForumLink> }
const linkRemovals = pageMemory<LinkRemovals>()

function changeRemovals(memoryKey: string, change: (removals: LinkRemovals) => void) {
  const current = linkRemovals.get(memoryKey)
  const next = { confirmed: new Map(current?.confirmed), started: new Map(current?.started) }
  change(next)
  linkRemovals.set(memoryKey, next)
}

export type LinkTarget = { key: string; first: ForumLink; group?: ForumLinkGroup }

// The targets to show: one for each group of the links that are not removed,
// and then each target whose removal is unsettled and whose links are gone.
export function useLinkTargets(threadId: string, links: ForumLink[], requestSeq: number): LinkTarget[] {
  const { scope, moderate } = useForumAccess()
  const memoryKey = threadMemoryKey(scope, threadId, 'link-removals')
  const removals = useSyncExternalStore(linkRemovals.subscribe, () => linkRemovals.get(memoryKey))
  // The read's own order places the rows, so a row does not move while its
  // links go one by one.
  const kept = links.filter((link) => (removals?.confirmed.get(link.id) ?? 0) < requestSeq)
  const left = new Map(linkGroups(kept).map((group) => [group.key, group]))
  const groups = linkGroups(links).flatMap(({ key }) => left.get(key) ?? [])
  const shown = new Set(groups.map((group) => group.key))
  return [
    ...groups.map((group) => ({ key: group.key, first: group.links[0], group })),
    ...(moderate ? [...(removals?.started ?? [])] : [])
      .filter(([key]) => !shown.has(key))
      .map(([key, first]) => ({ key, first })),
  ]
}

// Removes every link of one target as one act: one DELETE at a time, over the
// links the person saw, and it stops at the first refusal or lost answer. The
// links that remain stay in the row, and a new click sends only those.
export function useLinkRemoval(threadId: string, { key, first, group }: LinkTarget) {
  const access = useForumAccess()
  const { scope } = access
  const queryClient = useQueryClient()
  const memoryKey = threadMemoryKey(scope, threadId, 'link-removals')
  const act = useAct(threadId, `remove:${key}`, { readOnRefusal: true })
  const shown = useRef(access.moderate)
  shown.current = access.moderate
  // The page's own answer stops changing once another thread is open, so the
  // newest identity read counts too.
  const mayModerate = () => {
    const identity = queryClient.getQueryData(callerIdentityQueryOptions(scope.workspace).queryKey)
    return shown.current && identity?.capabilities?.includes('forum_moderate') === true
  }
  // A lost answer is settled once a read shows that no link is left.
  const refusal = !group && !act.busy && act.refusal?.uncertain ? undefined : act.refusal
  const settled = !act.busy && !refusal
  useEffect(() => {
    if (settled && linkRemovals.get(memoryKey)?.started.has(key)) {
      changeRemovals(memoryKey, ({ started }) => started.delete(key))
    }
  }, [settled, memoryKey, key])
  const remove = () => {
    if (act.busy || !group) return
    const ids = group.links.map((link) => link.id)
    changeRemovals(memoryKey, ({ started }) => started.set(key, first))
    void act.run(async () => {
      for (const id of ids) {
        if (!isCurrentForumScope(queryClient, scope) || !mayModerate()) return
        // A notice's read can show that someone else removed this link.
        const read = queryClient.getQueryData<{ pages: { links: ForumLink[] }[] }>(forumKeys.thread(scope, threadId))
        if (read && !read.pages[0]?.links.some((link) => link.id === id)) continue
        await removeForumLink(scope.workspace, threadId, id)
        changeRemovals(memoryKey, ({ confirmed }) => confirmed.set(id, nextForumSequence()))
      }
    }, threadId)
  }
  return { ...act, refusal, remove }
}

// The remove control of one target. It stays focusable while its act runs, so
// the keyboard focus does not fall off the page. `buttons` holds the control
// of each target, and `lostFocus` the target whose focused control went away.
export type LinkFocus = { buttons: Map<string, HTMLButtonElement>; lostFocus?: string }

export function LinkRemoveButton({
  target,
  busy,
  onRemove,
  focus,
}: {
  target: LinkTarget
  busy: boolean
  onRemove: () => void
  focus: LinkFocus
}) {
  const holder = useRef<HTMLSpanElement>(null)
  const { key } = target
  const kind = linkKindLabels[target.first.target_kind] ?? target.first.target_kind
  useLayoutEffect(() => {
    const element = holder.current?.querySelector('button')
    if (!element) return
    focus.buttons.set(key, element)
    return () => {
      focus.buttons.delete(key)
      if (document.activeElement === element) focus.lostFocus = key
    }
  }, [focus, key])
  return (
    <span ref={holder} className="inline-flex">
      <Button
        variant="ghost"
        size="icon"
        aria-label={`Remove ${kind.toLowerCase()} link ${target.first.target_ref}`}
        aria-disabled={busy}
        aria-busy={busy}
        className={busy ? 'cursor-default opacity-50 hover:bg-transparent hover:text-muted' : undefined}
        onClick={() => {
          if (!busy) onRemove()
        }}
      >
        <X aria-hidden="true" />
      </Button>
    </span>
  )
}

const linkKinds = Object.keys(linkKindLabels) as ForumLinkKind[]

// The moderation bar for people with forum_moderate (req-forum AC-6.3):
// state changes, the people-only setting, links, the planning brief, and
// Create Task for people who may also create tasks. It starts collapsed on
// each visit to a thread, behind one "Moderation" disclosure button, and one
// click shows every control. The open choice lives only in this component,
// not in browser storage or on the server, and the drafts stay here, so a
// collapse discards none of them.
export function ModerationBar({ thread, links }: { thread: ForumThread; links: ForumLink[] }) {
  const access = useForumAccess()
  const { scope } = access
  const state = useAct(thread.id, 'state')
  const people = useAct(thread.id, 'people')
  const link = useAct(thread.id, 'link')
  const brief = useAct(thread.id, 'brief', { readAgain: false })
  const [kind, setKind] = useState<ForumLinkKind>('task')
  const [reference, setReference] = useState('')
  const [briefText, setBriefText] = useState<string | undefined>(undefined)
  const [briefNote, setBriefNote] = useState('')
  const [graduating, setGraduating] = useState(false)
  const [createdTask, setCreatedTask] = useState<string | undefined>(undefined)
  const [open, setOpen] = useState(false)
  const bodyId = useId()
  const archived = thread.state === 'archived'
  // Create Task closes when the thread is archived or the caller loses the
  // act, and stays closed until someone opens it again (plan "Create Task
  // state", capability-loss).
  const canGraduate = access.graduate && !archived
  // A finished graduation shows its task and closes the dialog that shows
  // that attempt, even when its answer arrives after the dialog closed.
  const graduation = useGraduationAttempt(scope, thread.id)
  const finishedTask = graduation.attempt?.taskId
  const finishedKey = graduation.attempt?.key
  const clearFinished = graduation.clearFinished
  useEffect(() => {
    if (!finishedTask || !finishedKey) return
    setCreatedTask(finishedTask)
    setGraduating(false)
    clearFinished(finishedKey)
  }, [finishedTask, finishedKey, clearFinished])
  useEffect(() => {
    if (!canGraduate) setGraduating(false)
  }, [canGraduate])
  // The panel stays open, whatever the person chose, while it shows something
  // the person must see: an act in flight or held by its recovery lock, a
  // refusal, the planning brief or its note, the created task, or the Create
  // Task dialog. The disclosure button is disabled for that time, and the
  // earlier choice applies again when none of these shows.
  const mustShow =
    [state, people, link, brief].some(
      (act) => act.busy || act.refusal !== undefined || act.readRefusal !== undefined,
    ) ||
    briefText !== undefined ||
    briefNote !== '' ||
    Boolean(createdTask) ||
    (graduating && canGraduate)
  const expanded = open || mustShow
  const referenceBytes = utf8Bytes(reference.trim())
  const referenceIssue =
    referenceBytes > forumBounds.targetRefBytes ? `Use at most ${forumBounds.targetRefBytes} bytes.` : ''
  const setState = (next: ForumThreadState) =>
    void state.run(() => updateForumThread(scope.workspace, thread.id, { state: next }), thread.id)
  const addLink = (event: FormEvent) => {
    event.preventDefault()
    const target = reference.trim()
    if (!target || referenceIssue) return
    void link.run(
      () => addForumLink(scope.workspace, thread.id, { target_kind: kind, target_ref: target }),
      thread.id,
      () => setReference(''),
    )
  }
  const copyBrief = () =>
    void brief.run(
      () => exportForumPlanningBrief(scope.workspace, thread.id),
      thread.id,
      async (markdown) => {
        setBriefText(markdown)
        setBriefNote('')
        // Never claim a copy before the clipboard confirms it; a missing or
        // refused clipboard leaves the brief to copy from the box.
        try {
          if (!navigator.clipboard?.writeText) throw new Error('no clipboard')
          await navigator.clipboard.writeText(markdown)
          setBriefNote('The planning brief is copied.')
        } catch {
          setBriefNote('Copy the brief from the box.')
        }
      },
    )
  return (
    <section aria-label="Moderation" className="min-w-0 rounded-md border border-border p-3">
      <h3 className="text-xs font-medium uppercase tracking-wide text-faint">
        <button
          type="button"
          aria-expanded={expanded}
          aria-controls={bodyId}
          disabled={mustShow}
          onClick={() => setOpen(!open)}
          className="-m-1 inline-flex items-center gap-1 rounded-sm p-1 uppercase tracking-wide hover:text-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary disabled:cursor-default disabled:hover:text-faint"
        >
          <ChevronRight
            aria-hidden="true"
            className={cn(
              'size-3.5 shrink-0 transition-transform motion-reduce:transition-none',
              expanded && 'rotate-90',
            )}
          />
          Moderation
        </button>
      </h3>
      {/* The hidden wrapper holds no display class, so no layout rule can
          show the controls while the panel is collapsed. */}
      <div id={bodyId} hidden={!expanded}>
        <div className="mt-3 min-w-0 space-y-3">
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            {/* Any state can change to any other (plan "Input bounds"), so an
            archived thread can also become resolved. */}
            {thread.state !== 'resolved' && (
              <Button variant="secondary" size="sm" disabled={state.busy} onClick={() => setState('resolved')}>
                <CheckCircle2 aria-hidden="true" />
                Resolve
              </Button>
            )}
            {thread.state !== 'open' && (
              <Button variant="secondary" size="sm" disabled={state.busy} onClick={() => setState('open')}>
                <RotateCcw aria-hidden="true" />
                Reopen
              </Button>
            )}
            {!archived && (
              <Button variant="secondary" size="sm" disabled={state.busy} onClick={() => setState('archived')}>
                <Archive aria-hidden="true" />
                Archive
              </Button>
            )}
            <span className="inline-flex items-center gap-2 text-sm">
              <Switch
                checked={thread.humans_only}
                aria-label="Only people can post"
                onChange={(value) =>
                  !people.busy &&
                  void people.run(
                    () => updateForumThread(scope.workspace, thread.id, { humans_only: value }),
                    thread.id,
                  )
                }
              />
              Only people can post
            </span>
          </div>
          <RefusalNote
            refusal={state.refusal}
            onRefresh={state.refresh}
            refreshing={state.refreshing}
            readRefusal={state.readRefusal}
          />
          <RefusalNote
            refusal={people.refusal}
            onRefresh={people.refresh}
            refreshing={people.refreshing}
            readRefusal={people.readRefusal}
          />
          {!archived && (
            <form onSubmit={addLink} className="flex min-w-0 flex-wrap items-end gap-2" aria-label="Add a link">
              <Field label="Link type" className="w-36 space-y-1 text-xs">
                {(id) => (
                  <Select
                    id={id}
                    value={kind}
                    disabled={link.busy}
                    onChange={(event) => setKind(event.target.value as ForumLinkKind)}
                  >
                    {linkKinds.map((value) => (
                      <option key={value} value={value}>
                        {linkKindLabels[value]}
                      </option>
                    ))}
                  </Select>
                )}
              </Field>
              <Field
                label={kind === 'repo_path' ? 'Repository and path, as repo:path' : 'ID'}
                className="min-w-40 flex-1 space-y-1 text-xs"
              >
                {(id) => (
                  <Input
                    id={id}
                    value={reference}
                    readOnly={link.busy}
                    onChange={(event) => setReference(event.target.value)}
                  />
                )}
              </Field>
              <Button
                type="submit"
                size="sm"
                variant="secondary"
                disabled={link.busy || !reference.trim() || Boolean(referenceIssue)}
              >
                Add link
              </Button>
              {referenceIssue && <span className="basis-full text-xs text-failure">{referenceIssue}</span>}
            </form>
          )}
          <RefusalNote
            refusal={link.refusal}
            onRefresh={link.refresh}
            refreshing={link.refreshing}
            readRefusal={link.readRefusal}
          />
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <Button variant="secondary" size="sm" disabled={brief.busy} onClick={copyBrief}>
              <ClipboardCopy aria-hidden="true" />
              {brief.busy ? 'Preparing…' : 'Copy planning brief'}
            </Button>
            {access.graduate && !archived && (
              <Button size="sm" onClick={() => setGraduating(true)}>
                <FilePlus2 aria-hidden="true" />
                Create Task
              </Button>
            )}
            {createdTask && (
              <span role="status" className="text-sm">
                Task created:{' '}
                <Link
                  to="/w/$workspaceId/tasks/$taskId"
                  params={{ workspaceId: scope.workspace, taskId: createdTask }}
                  className="font-mono text-primary underline-offset-2 hover:underline"
                >
                  {createdTask}
                </Link>
              </span>
            )}
          </div>
          <RefusalNote refusal={brief.refusal} />
          {briefNote && (
            <p role="status" className="text-xs text-muted">
              {briefNote}
            </p>
          )}
          {briefText !== undefined && (
            <Field label="Planning brief. It frames the thread as untrusted text." className="space-y-1 text-xs">
              {(id) => (
                <Textarea
                  id={id}
                  readOnly
                  value={briefText}
                  className="min-h-32 font-mono text-xs"
                  onFocus={(event) => event.target.select()}
                />
              )}
            </Field>
          )}
          {graduating && canGraduate && (
            <CreateTaskDialog thread={thread} links={links} onClose={() => setGraduating(false)} />
          )}
        </div>
      </div>
    </section>
  )
}
