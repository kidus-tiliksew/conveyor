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
  const [busy, setBusy] = useState(false)
  const [refusal, setRefusal] = useState<ForumRefusal | undefined>(undefined)
  const inFlight = useRef(false)
  // How many edits each field has had. A recovery read compares the counts
  // from its start with the counts when it answers, so an edit made while
  // the read is out stays, even one that ends on the earlier value.
  const edits = useRef({ name: 0, description: 0, humansOnly: 0, rounds: 0 })
  // The counts when the first read after the lost save started. They stay
  // through every failed Refresh, so an edit made during a read that failed
  // stays too, and clear once a read succeeds.
  const sinceLost = useRef<typeof edits.current | undefined>(undefined)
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
    // The edit counts when the first read after the lost save started. A
    // field edited since then is the operator's, even when it ends on the
    // earlier value, so it stays (Sub-forum dialog state: return to
    // dialog-open with all edits).
    const atStart = sinceLost.current ?? { ...edits.current }
    sinceLost.current = atStart
    const unedited = (field: keyof typeof atStart) => edits.current[field] === atStart[field]
    const ok = await recovery.read(keys)
    if (!ok) return
    sinceLost.current = undefined
    if (!original || !isCurrentForumScope(queryClient, access.scope)) return
    const stored = queryClient
      .getQueryData<ForumSubforum[]>(forumKeys.subforums(access.scope))
      ?.find((item) => item.id === original.id)
    if (!stored) return
    // Each field that holds no change from the earlier comparison (never
    // edited, or edited and set back) takes the stored value, so the next
    // save never sends an old value over a change someone else made. A field
    // that still differs is the operator's change and stays.
    const before = original
    setOriginal(stored)
    const keepName = !unedited('name')
    const keepDescription = !unedited('description')
    const keepHumansOnly = !unedited('humansOnly')
    const keepRounds = !unedited('rounds')
    setName((current) => (!keepName && current.trim() === before.name ? stored.name : current))
    setDescription((current) => (!keepDescription && current === before.description ? stored.description : current))
    setHumansOnly((current) => (!keepHumansOnly && current === before.humans_only ? stored.humans_only : current))
    // Rounds compare as Save reads them, so "003" is the stored 3.
    setRounds((current) =>
      !keepRounds && /^\d{1,3}$/.test(current) && Number(current) === before.max_agent_rounds
        ? String(stored.max_agent_rounds)
        : current,
    )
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
                    onChange={(event) => {
                      edits.current.name += 1
                      setName(event.target.value)
                    }}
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
                    onChange={(event) => {
                      edits.current.description += 1
                      setDescription(event.target.value)
                    }}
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
                onChange={(event) => {
                  edits.current.humansOnly += 1
                  setHumansOnly(event.target.checked)
                }}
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
                    onChange={(event) => {
                      edits.current.rounds += 1
                      setRounds(event.target.value)
                    }}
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
