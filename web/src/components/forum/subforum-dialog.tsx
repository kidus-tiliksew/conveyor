import { useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useEffect, useRef, useState } from 'react'
import {
  archiveForumSubforum,
  codePoints,
  createForumSubforum,
  type ForumRefusal,
  forumBounds,
  forumKeys,
  forumRefusal,
  isCurrentForumScope,
  updateForumSubforum,
} from '../../lib/forum'
import type { ForumSubforum } from '../../lib/types'
import { useForumAccess } from '../../pages/forum'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Input, Textarea } from '../ui/input'
import { Field, RefusalNote, useRecoveryLock } from './composer'

export type SubforumDialogMode =
  | { kind: 'create' }
  | { kind: 'edit'; subforum: ForumSubforum }
  | { kind: 'archive'; subforum: ForumSubforum }

// Operator settings for sub-forums (req-forum AC-6.3; component-forum
// invariant 2 and 11): add one, edit its name, description, people-only
// setting, and agent round limit, or archive it. The address (slug) is set
// once. Threads keep their own setting when a sub-forum default changes.
export function SubforumDialog({
  mode,
  onClose,
  onDone,
}: {
  mode: SubforumDialogMode
  onClose: () => void
  onDone: () => void
}) {
  const access = useForumAccess()
  const queryClient = useQueryClient()
  // The stored sub-forum the edits compare against. After a lost answer and
  // a successful rail read it is the sub-forum that read returned, so the
  // next save sends every field that differs from what is stored (write then
  // fail: reconcile other ambiguous edits by GET first).
  const [original, setOriginal] = useState(mode.kind === 'create' ? undefined : mode.subforum)
  const [slug, setSlug] = useState('')
  const [name, setName] = useState(original?.name ?? '')
  const [description, setDescription] = useState(original?.description ?? '')
  const [humansOnly, setHumansOnly] = useState(original?.humans_only ?? false)
  const [rounds, setRounds] = useState(String(original?.max_agent_rounds ?? 3))
  // The fields the operator changed in this dialog. After a lost answer the
  // read that reconciles the save also brings every other field up to the
  // stored value, so the next save never sends an old value over a change
  // someone else made.
  const touched = useRef(new Set<string>())
  const edit =
    <T,>(field: string, set: (value: T) => void) =>
    (value: T) => {
      touched.current.add(field)
      set(value)
    }
  const [busy, setBusy] = useState(false)
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const inFlight = useRef(false)
  const recovery = useRecoveryLock()

  const roundsValue = /^\d{1,3}$/.test(rounds) ? Number(rounds) : Number.NaN
  const problems = {
    slug:
      mode.kind === 'create' && !forumBounds.slug.test(slug)
        ? 'Use 1 to 40 lowercase letters, digits, or hyphens. Start with a letter or digit.'
        : '',
    name:
      codePoints(name.trim()) < 1 || codePoints(name.trim()) > forumBounds.subforumName
        ? `Use 1 to ${forumBounds.subforumName} characters.`
        : '',
    description:
      codePoints(description) > forumBounds.subforumDescription
        ? `Use at most ${forumBounds.subforumDescription} characters.`
        : '',
    rounds:
      Number.isInteger(roundsValue) && roundsValue >= 0 && roundsValue <= forumBounds.maxAgentRounds
        ? ''
        : `Use a whole number from 0 to ${forumBounds.maxAgentRounds}.`,
  }
  const changes: Record<string, unknown> = {}
  if (original) {
    if (name.trim() !== original.name) changes.name = name.trim()
    if (description !== original.description) changes.description = description
    if (humansOnly !== original.humans_only) changes.humans_only = humansOnly
    if (roundsValue !== original.max_agent_rounds) changes.max_agent_rounds = roundsValue
  }
  const invalid =
    mode.kind !== 'archive' &&
    (Boolean(problems.slug || problems.name || problems.description || problems.rounds) ||
      (mode.kind === 'edit' && Object.keys(changes).length === 0))

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (inFlight.current || recovery.locked || invalid) return
    inFlight.current = true
    setBusy(true)
    setRefusal(undefined)
    try {
      if (mode.kind === 'create') {
        await createForumSubforum(access.scope.workspace, {
          slug,
          name: name.trim(),
          description,
          humans_only: humansOnly,
          max_agent_rounds: roundsValue,
        })
      } else if (mode.kind === 'edit') {
        await updateForumSubforum(access.scope.workspace, mode.subforum.id, changes)
      } else {
        await archiveForumSubforum(access.scope.workspace, mode.subforum.id)
      }
      if (!isCurrentForumScope(queryClient, access.scope)) return
      onDone()
    } catch (error) {
      if (!isCurrentForumScope(queryClient, access.scope)) return
      const next = forumRefusal(error, { write: true })
      setRefusal(next)
      // A lost answer leaves the change unknown: read the rail again (write
      // then fail: reconcile other ambiguous edits by GET first). Save stays
      // locked, with Refresh, until that read succeeds.
      if (next.uncertain) await reconcile([forumKeys.subforums(access.scope)])
    } finally {
      inFlight.current = false
      setBusy(false)
    }
  }
  const reconcile = async (keys?: Parameters<typeof recovery.read>[0]) => {
    const ok = await recovery.read(keys)
    if (!ok || !original || !isCurrentForumScope(queryClient, access.scope)) return
    const stored = queryClient
      .getQueryData<ForumSubforum[]>(forumKeys.subforums(access.scope))
      ?.find((item) => item.id === original.id)
    if (!stored) return
    setOriginal(stored)
    if (!touched.current.has('name')) setName(stored.name)
    if (!touched.current.has('description')) setDescription(stored.description)
    if (!touched.current.has('humans_only')) setHumansOnly(stored.humans_only)
    if (!touched.current.has('max_agent_rounds')) setRounds(String(stored.max_agent_rounds))
  }
  const close = () => {
    if (!busy) onClose()
  }
  // Settings leave with the operator's access: the dialog closes and keeps
  // nothing it was editing.
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose
  useEffect(() => {
    if (!access.manage) onCloseRef.current()
  }, [access.manage])
  if (!access.manage) return null
  const title =
    mode.kind === 'create'
      ? 'Add sub-forum'
      : mode.kind === 'edit'
        ? `Edit ${mode.subforum.name}`
        : `Archive ${mode.subforum.name}`
  return (
    <Dialog label={title} onClose={close}>
      <form onSubmit={submit} className="space-y-3 p-5">
        <h2 className="text-base font-semibold [overflow-wrap:anywhere]">{title}</h2>
        {mode.kind === 'archive' ? (
          <p className="text-sm text-muted">
            The sub-forum leaves the list and takes no new threads. Its threads stay readable under All sub-forums and
            by their links.
          </p>
        ) : (
          <>
            {mode.kind === 'create' && (
              <Field label="Address">
                {(id) => (
                  <>
                    <Input
                      id={id}
                      value={slug}
                      readOnly={busy}
                      onChange={(event) => setSlug(event.target.value)}
                      placeholder="design-reviews"
                    />
                    <span className="block text-xs text-faint">You cannot change the address later.</span>
                    {slug && problems.slug && <span className="block text-xs text-failure">{problems.slug}</span>}
                  </>
                )}
              </Field>
            )}
            <Field label="Name">
              {(id) => (
                <>
                  <Input
                    id={id}
                    value={name}
                    readOnly={busy}
                    onChange={(event) => edit('name', setName)(event.target.value)}
                  />
                  {problems.name && name && <span className="block text-xs text-failure">{problems.name}</span>}
                </>
              )}
            </Field>
            <Field label="Description">
              {(id) => (
                <>
                  <Textarea
                    id={id}
                    value={description}
                    readOnly={busy}
                    onChange={(event) => edit('description', setDescription)(event.target.value)}
                  />
                  {problems.description && <span className="block text-xs text-failure">{problems.description}</span>}
                </>
              )}
            </Field>
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={humansOnly}
                disabled={busy}
                onChange={(event) => edit('humans_only', setHumansOnly)(event.target.checked)}
              />
              Only people can post in new threads
            </label>
            <Field label="Agent rounds for each thread">
              {(id) => (
                <>
                  <Input
                    id={id}
                    inputMode="numeric"
                    value={rounds}
                    readOnly={busy}
                    onChange={(event) => edit('max_agent_rounds', setRounds)(event.target.value)}
                    className="w-24"
                  />
                  <span className="block text-xs text-faint">
                    Companions read this number. Conveyor does not count rounds.
                  </span>
                  {problems.rounds && <span className="block text-xs text-failure">{problems.rounds}</span>}
                </>
              )}
            </Field>
          </>
        )}
        <RefusalNote
          refusal={refusal}
          onRefresh={recovery.state === 'failed' ? () => void reconcile() : undefined}
          refreshing={recovery.state === 'reading'}
          readRefusal={recovery.readRefusal}
        />
        <div className="flex justify-end gap-2">
          <Button type="button" variant="ghost" disabled={busy} onClick={close}>
            Cancel
          </Button>
          <Button
            type="submit"
            variant={mode.kind === 'archive' ? 'danger' : 'default'}
            disabled={busy || recovery.locked || invalid}
          >
            {busy ? 'Saving…' : mode.kind === 'create' ? 'Add sub-forum' : mode.kind === 'edit' ? 'Save' : 'Archive'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
