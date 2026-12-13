import { useIsMutating, useMutation, useMutationState, useQuery, useQueryClient } from '@tanstack/react-query'
import { Bell } from 'lucide-react'
import { type ReactNode, useEffect, useId, useRef, useState } from 'react'
import {
  fetchNotificationPreferences,
  maxDigestUTCHour,
  type NotificationCategory,
  type NotificationDigestCadence,
  type NotificationMode,
  type NotificationPreferences,
  NotificationPreferencesError,
  type NotificationPreferencesUpdate,
  type NotificationTaskScope,
  notificationCategoryKeys,
  notificationDigestCadences,
  notificationModes,
  notificationPreferencesQueryKey,
  notificationTaskScopes,
  saveNotificationPreferences,
} from '../../lib/notifications'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Select } from '../ui/input'

// The person's notification preferences on Settings
// (req-operator-notifications AC-4.1, AC-4.2; component-operator-notifications,
// Public surfaces and State and failure; component-web-dashboard, Settings).
//
// S is the latest usable server projection: a read or save answer with a
// lower version than the one shown never replaces it. D is the person's
// edits, one intent per field, with the projection they started from. The
// form shows S with D applied, so a save after a newer read keeps every
// unrelated change from elsewhere. A save sends the whole writable set with
// the version of S. A newer S, or a 412, puts the card in review: the person
// sees the current values beside each edit and saves again on purpose. The
// card never retries a save by itself.

type FieldKey = string
type FieldValue = string | number | null
type Draft = { base: NotificationPreferences; edits: Map<FieldKey, FieldValue> }
// The exact submitted payload and version stay with the pending mutation,
// and so do the draft and its base, so a card that mounts while the save runs
// can take the person's edits back if the save is refused (the plan: "Keep the
// exact submitted payload and version with the pending mutation").
type Sent = {
  id: number
  update: NotificationPreferencesUpdate
  version: number
  session: unknown
  draft: Draft
  // The publication order when the save started. A same-version reply does
  // not replace a projection that a later read published after that point.
  orderAtStart: number
}
type Status = { text: string; failed: boolean } | null
// The read that follows a 412. Only a read that started after the refusal,
// is not older than S, and answers a version past the refused one unlocks
// Save. An older or same-version answer is stale. A failed read keeps the draft and
// the notice (component-operator-notifications, State and failure).
type Conflict = { message: string; sentVersion: number; read: 'reading' | 'failed' | 'stale' | 'ready' }

const categoryLabels: Record<NotificationCategory, string> = {
  approvals: 'Approvals',
  failures: 'Failures',
  proposals: 'Proposals',
  feedback: 'Feedback',
  completions: 'Completions',
  forum: 'Forum',
}

const categoryHints: Record<NotificationCategory, string> = {
  approvals: 'A task waits for your approval or your answer.',
  failures: 'A task fails, stops, or cannot merge.',
  proposals: 'A document change waits for a decision.',
  feedback: 'A feedback report or a reply arrives.',
  completions: 'A task merges.',
  forum: 'Replies to threads you follow and direct mentions.',
}

const modeLabels: Record<NotificationMode, string> = { off: 'Off', immediate: 'Immediate', digest: 'Digest' }
const cadenceLabels: Record<NotificationDigestCadence, string> = { hourly: 'Hourly', daily: 'Daily' }
const scopeLabels: Record<NotificationTaskScope, string> = {
  all: 'All tasks',
  subscribed: 'Subscribed tasks',
}
const useDefault = 'Use default'
const digestHours = Array.from({ length: maxDigestUTCHour + 1 }, (_, hour) => hour)

const categoryKey = (category: NotificationCategory) => `categories.${category}`
const cadenceKey = 'digest.cadence'
const hourKey = 'digest.utc_hour'
const scopeKey = 'default_task_scope'
const workspacePrefix = 'workspace:'
const workspaceKey = (id: string) => `${workspacePrefix}${id}`

function hourLabel(hour: number) {
  return `${String(hour).padStart(2, '0')}:00 UTC`
}

/** The value of one field in a projection. An override absent is null: the workspace uses the default. */
function fieldValue(set: NotificationPreferences, key: FieldKey): FieldValue {
  if (key.startsWith(workspacePrefix)) {
    // An own property only: a workspace ID such as "constructor" must not
    // read an inherited value.
    const workspaceID = key.slice(workspacePrefix.length)
    return Object.hasOwn(set.workspace_task_scopes, workspaceID) ? set.workspace_task_scopes[workspaceID] : null
  }
  if (key === cadenceKey) return set.digest.cadence
  if (key === hourKey) return set.digest.utc_hour
  if (key === scopeKey) return set.default_task_scope
  return set.categories[key.slice('categories.'.length) as NotificationCategory]
}

function editedValue(set: NotificationPreferences, edits: Map<FieldKey, FieldValue>, key: FieldKey): FieldValue {
  return edits.has(key) ? (edits.get(key) as FieldValue) : fieldValue(set, key)
}

/**
 * The whole PUT document: S with the person's edits applied. It holds all
 * six categories, the default scope, both digest fields for either cadence,
 * and an override only for each workspace that S lists. "Use default" leaves
 * the key out, and no override left is an empty object
 * (component-operator-notifications, Public surfaces).
 */
function buildUpdate(set: NotificationPreferences, edits: Map<FieldKey, FieldValue>): NotificationPreferencesUpdate {
  const categories = Object.fromEntries(
    notificationCategoryKeys.map((category) => [category, editedValue(set, edits, categoryKey(category))]),
  ) as NotificationPreferencesUpdate['categories']
  const overrides: Array<[string, NotificationTaskScope]> = []
  for (const workspace of set.workspaces) {
    const scope = editedValue(set, edits, workspaceKey(workspace.id))
    if (scope !== null) overrides.push([workspace.id, scope as NotificationTaskScope])
  }
  return {
    categories,
    default_task_scope: editedValue(set, edits, scopeKey) as NotificationTaskScope,
    digest: {
      cadence: editedValue(set, edits, cadenceKey) as NotificationDigestCadence,
      utc_hour: editedValue(set, edits, hourKey) as number,
    },
    workspace_task_scopes: Object.fromEntries(overrides),
  }
}

/** The workspace IDs of override edits whose workspace S no longer lists. */
function unavailableWorkspaces(set: NotificationPreferences, edits: Map<FieldKey, FieldValue>) {
  const listed = new Set(set.workspaces.map((workspace) => workspace.id))
  return [...edits.keys()]
    .filter((key) => key.startsWith(workspacePrefix))
    .map((key) => key.slice(workspacePrefix.length))
    .filter((id) => !listed.has(id))
}

/** S keeps the higher version. The same version brings fresh workspace and mail facts. */
function newer(current: NotificationPreferences | null | undefined, next: NotificationPreferences) {
  return current && current.version > next.version ? current : next
}

// The query cache keeps the highest version it has seen. A read or a save
// answer with a lower version never replaces it, and a same-version answer
// brings fresh workspace and mail facts. The cache is the only copy of S, so
// a remount shows the same set (component-web-dashboard invariant 14).
function keepHighest(cached: unknown, next: unknown) {
  return newer(cached as NotificationPreferences | undefined, next as NotificationPreferences)
}

const readErrorMessage =
  'Conveyor could not read your notification settings. The form shows the last settings that Conveyor read.'

// The unresolved read error of this person's settings. One element only, so
// the shell's workspace switch, which removes keys whose second element is
// the old workspace, never removes it.
const readErrorKey = ['notification-read-error'] as const
// Saves of the one person-scoped set, so a card that mounts while an earlier
// card's save runs waits for it (the plan: "Serialize saves").
const saveMutationKey = ['notification-preferences-save'] as const
// The order of usable publications to S in this page. A direct read notes it
// when it starts. A same-version answer does not replace S when a usable
// publication came after that start, because the later read's facts win. An
// order marker, not elapsed time, decides (the plan: "Accept updated
// workspace and mail metadata at the same version").
let publicationOrder = 0
// The window event that a save sends after its success or refusal handler
// has finished. Only the smoke test reads it, to wait for a save's handler
// before it checks what the handler left. A window event, not a performance
// mark, because the test's fake clock replaces performance.mark.
const saveSettledEvent = 'conveyor:notification-save-settled'

export function NotificationsCard() {
  const id = useId()
  const queryClient = useQueryClient()
  const queryKey = notificationPreferencesQueryKey()
  // The query object of this key stands for the sign-in session that reads
  // it. Sign-out and sign-in clear the whole cache, which removes this object,
  // so a request that started under another object belongs to an earlier
  // session and publishes nothing (the plan: "rely on the existing session
  // cache clear on sign-out"; component-web-dashboard invariant 25, own
  // account).
  const cacheSession = () => queryClient.getQueryCache().find({ queryKey, exact: true })
  // A query read clears the read error only when its answer is usable: not
  // older than S. An older answer still ends the fetch as a success, so the
  // query alone cannot tell (the plan's Controls: "after an unresolved read
  // error").
  const usableRead = useRef<() => void>(() => {})
  const query = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      const read = await fetchNotificationPreferences(signal)
      const cached = queryClient.getQueryData<NotificationPreferences>(queryKey)
      if (!cached || read.version >= cached.version) {
        publicationOrder++
        usableRead.current()
      }
      return read
    },
    structuralSharing: keepHighest,
    // S and its version stay for the whole sign-in session, like the read
    // error below. With the default five-minute retention, an unused entry
    // would expire while the person is away, and the first reply after the
    // return would pass the version check with nothing to compare against.
    // The cache clear on sign-out and sign-in still ends both (the plan:
    // "Reject older versions that arrive late" and "rely on the existing
    // session cache clear on sign-out").
    gcTime: Number.POSITIVE_INFINITY,
  })
  const server = query.data ?? null
  const [draft, setDraft] = useState<Draft | null>(null)
  const [conflict, setConflict] = useState<Conflict | null>(null)
  const [needsRead, setNeedsRead] = useState<string | null>(null)
  // The unresolved read error. A failed query read or direct GET sets it.
  // Only a usable read clears it, and Discard changes leaves it, so Save
  // stays locked and Read settings again stays until a read succeeds. It
  // lives in the query cache beside S, with no garbage collection, so it
  // outlives the card when the person leaves Settings and returns, and the
  // cache clear on sign-out and sign-in ends it with the session (the plan's
  // Controls: "after an unresolved read error"; component-web-dashboard
  // invariant 14).
  const readErrorQuery = useQuery({
    queryKey: readErrorKey,
    queryFn: () => queryClient.getQueryData<string | null>(readErrorKey) ?? null,
    initialData: null,
    staleTime: Number.POSITIVE_INFINITY,
    gcTime: Number.POSITIVE_INFINITY,
  })
  const readError = readErrorQuery.data
  const setReadError = (value: string | null) => queryClient.setQueryData<string | null>(readErrorKey, value)
  const [invalid, setInvalid] = useState<string | null>(null)
  const [status, setStatus] = useState<Status>(null)
  const [reading, setReading] = useState(false)
  const activeSave = useRef(0)
  const conflictRead = useRef(0)
  const readAbort = useRef<AbortController | null>(null)
  const mounted = useRef(true)
  usableRead.current = () => setReadError(null)

  useEffect(() => {
    if (query.isError && query.errorUpdateCount > 0) setReadError(readErrorMessage)
  }, [query.isError, query.errorUpdateCount])

  // A direct GET that the card no longer shows stops when the card unmounts
  // (the plan: "Pass the query abort signal into GET").
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
      readAbort.current?.abort()
    }
  }, [])

  // One GET that starts now, after any GET in flight is cancelled, so it
  // never is a read that began before a refusal. It returns the projection
  // that this GET answered, or null when it failed. An answer with a lower
  // version than S goes nowhere: it does not enter the cache and clears no
  // read error. An answer or failure that arrives after the session's cache
  // was cleared, or after the card unmounted, publishes nothing.
  const freshRead = async () => {
    const session = cacheSession()
    const controller = new AbortController()
    readAbort.current = controller
    setReading(true)
    try {
      await queryClient.cancelQueries({ queryKey, exact: true })
      const orderAtStart = publicationOrder
      const read = await fetchNotificationPreferences(controller.signal)
      if (controller.signal.aborted || cacheSession() !== session) return null
      const cached = queryClient.getQueryData<NotificationPreferences>(queryKey)
      if (!cached || read.version >= cached.version) {
        // At the same version, a usable publication made after this GET
        // started came from a later read, so its workspace and mail facts
        // win.
        const publishedAfterStart = publicationOrder !== orderAtStart
        if (!cached || read.version > cached.version || !publishedAfterStart) {
          publicationOrder++
          queryClient.setQueryData<NotificationPreferences>(queryKey, (current) => newer(current, read))
        }
        setReadError(null)
      }
      return { read, current: cached }
    } catch {
      if (!controller.signal.aborted && cacheSession() === session) setReadError(readErrorMessage)
      return null
    } finally {
      if (readAbort.current === controller) readAbort.current = null
      setReading(false)
    }
  }

  // The read that a 412 requires. Only an answer that advances past the
  // refused version, and is not older than S, unlocks Save ("Save refused as
  // stale or conflict shown" in the plan's state table).
  const readAfterRefusal = async () => {
    const token = ++conflictRead.current
    setConflict((current) => current && { ...current, read: 'reading' })
    const result = await freshRead()
    if (token !== conflictRead.current) return
    if (!result) {
      setConflict((current) => current && { ...current, read: 'failed' })
      return
    }
    const { read, current: cached } = result
    const usable = !cached || read.version >= cached.version
    setConflict(
      (current) => current && { ...current, read: usable && read.version > current.sentVersion ? 'ready' : 'stale' },
    )
  }

  // The read that a 428 or a failed read requires. A fresh answer at the
  // version of S, or a newer one, satisfies it. An older answer does not
  // ("Save failed for another reason" in the plan's state table).
  const readAgain = async () => {
    const result = await freshRead()
    if (!result) return
    const { read, current: cached } = result
    if (cached && read.version < cached.version) return
    setNeedsRead(null)
  }

  // A save's copy of the draft, its base, the payload, and the result leaves
  // the mutation cache when the save succeeds or when a card shows its
  // refusal. Only a refusal that arrives while no card is mounted stays,
  // until the next card takes it back or the session's cache clear removes
  // it (the plan: "Keep the draft and its edit base in card state. Keep the
  // exact submitted payload and version with the pending mutation").
  const releaseSave = (sent: Sent) => {
    const mutations = queryClient.getMutationCache()
    for (const mutation of mutations.findAll({ mutationKey: saveMutationKey })) {
      if (mutation.state.variables === sent) mutations.remove(mutation)
    }
  }

  const save = useMutation({
    mutationKey: saveMutationKey,
    gcTime: Number.POSITIVE_INFINITY,
    retry: false,
    mutationFn: (sent: Sent) => saveNotificationPreferences(sent.update, sent.version),
    onSuccess: async (saved, sent) => {
      // A reply from an earlier session never enters this session's cache.
      if (sent.id !== activeSave.current || cacheSession() !== sent.session) return
      // A GET that started before the save can answer the older set. Cancel
      // it before the saved set goes in the cache.
      await queryClient.cancelQueries({ queryKey, exact: true })
      if (cacheSession() !== sent.session) return
      // The save is complete either way. At the same version, a usable
      // publication made after the save started came from a later read, so
      // its workspace and mail facts win over the reply's, which the server
      // took before its write (the plan: "Accept updated workspace and mail
      // metadata at the same version" and "Do not send override keys absent
      // from the latest accessible workspace list").
      const cached = queryClient.getQueryData<NotificationPreferences>(queryKey)
      const publishedAfterStart = publicationOrder !== sent.orderAtStart
      if (!cached || saved.version > cached.version || (saved.version === cached.version && !publishedAfterStart)) {
        publicationOrder++
        queryClient.setQueryData<NotificationPreferences>(queryKey, (current) => newer(current, saved))
      }
      releaseSave(sent)
      save.reset()
      setDraft(null)
      setConflict(null)
      setInvalid(null)
      setStatus({ text: 'Your notification settings are saved.', failed: false })
    },
    onError: (cause, sent) => {
      if (sent.id !== activeSave.current || cacheSession() !== sent.session) return
      // A card that unmounted leaves the refusal to the next card.
      if (!mounted.current) return
      releaseSave(sent)
      save.reset()
      applyRefusal(cause, sent)
    },
    onSettled: () => {
      window.dispatchEvent(new Event(saveSettledEvent))
    },
  })

  // The state table's "Save in flight / Save answers ..." columns: hold D and
  // show the refusal (412 conflict and its fresh read, 422, 428, or another
  // error).
  function applyRefusal(cause: unknown, sent: Sent) {
    const refused = cause instanceof NotificationPreferencesError ? cause : null
    const message = cause instanceof Error ? cause.message : 'Conveyor could not save your notification settings.'
    switch (refused?.status) {
      case 412:
        setStatus(null)
        setConflict({ message, sentVersion: sent.version, read: 'reading' })
        void readAfterRefusal()
        return
      case 422:
        setStatus(null)
        setInvalid(message)
        return
      case 428:
        setStatus(null)
        setNeedsRead(message)
        return
      default:
        setStatus({ text: message, failed: true })
    }
  }

  // A save that an earlier card started and that was refused after that card
  // unmounted: this card takes back its draft and shows its refusal, so a
  // 412 still reads the current set and keeps the unsaved edits
  // (req-operator-notifications AC-4.2).
  const refusedSaves = useMutationState({
    filters: { mutationKey: saveMutationKey, status: 'error' },
    select: (mutation) => mutation,
  })
  useEffect(() => {
    const pending = refusedSaves.filter((mutation) => {
      const sent = mutation.state.variables as Sent | undefined
      return sent && sent.session === cacheSession()
    })
    const latest = pending.at(-1)
    if (!latest) return
    const sent = latest.state.variables as Sent
    // Taking the refusal back releases every kept copy.
    for (const mutation of pending) releaseSave(mutation.state.variables as Sent)
    setDraft(sent.draft)
    applyRefusal(latest.state.error, sent)
  })

  const savesRunning = useIsMutating({ mutationKey: saveMutationKey })
  const busy = save.isPending || savesRunning > 0
  const readFailed = readError !== null
  const base = draft?.base ?? server
  const edits = draft?.edits ?? new Map<FieldKey, FieldValue>()
  const shown = (key: FieldKey) => (server ? editedValue(server, edits, key) : null)

  const edit = (key: FieldKey, value: FieldValue) => {
    if (!server || !base || busy) return
    const next = new Map(edits)
    // An edit back to a value that both the draft's base and S hold is no
    // edit, so undoing every edit returns the form to clean.
    if (value === fieldValue(base, key) && value === fieldValue(server, key)) next.delete(key)
    else next.set(key, value)
    setDraft(next.size === 0 && !conflict ? null : { base, edits: next })
    setInvalid(null)
    setStatus(null)
  }

  // Discard clears D, a conflict, and every save refusal, including a 428
  // notice. A failed read stays, because it comes from the query
  // (the plan's Controls: "It clears D and conflict or save status, not a
  // read error").
  const discard = () => {
    conflictRead.current++
    setDraft(null)
    setConflict(null)
    setNeedsRead(null)
    setInvalid(null)
    setStatus(null)
  }

  const removeUnavailable = (ids: string[]) => {
    if (!draft) return
    const next = new Map(draft.edits)
    for (const workspace of ids) next.delete(workspaceKey(workspace))
    setDraft(next.size === 0 && !conflict ? null : { ...draft, edits: next })
    // Removing an edit is an edit, so it ends a 422 lock like any other edit
    // (the plan's Controls: "After 422, require an edit before resubmission").
    setInvalid(null)
  }

  if (!server) {
    return (
      <CardFrame id={id} saved={null}>
        {query.isError ? (
          <div className="space-y-2" role="alert">
            <p className="text-sm text-failure">{query.error.message}</p>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={query.isFetching}
              onClick={() => void query.refetch()}
            >
              Try again
            </Button>
          </div>
        ) : (
          <p className="text-sm text-muted" role="status">
            Loading your notification settings…
          </p>
        )}
      </CardFrame>
    )
  }

  const update = buildUpdate(server, edits)
  const changed = JSON.stringify(update) !== JSON.stringify(buildUpdate(server, new Map()))
  const unavailable = unavailableWorkspaces(server, edits)
  const conflictReady = conflict?.read === 'ready' && server.version > conflict.sentVersion
  const reviewing = Boolean(draft && (conflict || server.version !== draft.base.version))
  const saveDisabled =
    busy ||
    // A direct read is a required reload: a 412 reload, a 428 reload, or a
    // retry after a read error (the plan's Controls: "during a required
    // reload").
    reading ||
    !draft ||
    !changed ||
    Boolean(invalid) ||
    Boolean(needsRead) ||
    readFailed ||
    unavailable.length > 0 ||
    Boolean(conflict && !conflictReady)

  const submit = () => {
    if (saveDisabled) return
    const sent: Sent = {
      id: activeSave.current + 1,
      update,
      version: server.version,
      session: cacheSession(),
      draft: draft as Draft,
      orderAtStart: publicationOrder,
    }
    activeSave.current = sent.id
    setStatus(null)
    save.mutate(sent)
  }

  const workspaceName = (workspaceID: string) =>
    server.workspaces.find((workspace) => workspace.id === workspaceID)?.name ??
    draft?.base.workspaces.find((workspace) => workspace.id === workspaceID)?.name ??
    workspaceID

  const describe = (key: FieldKey, value: FieldValue) => {
    if (key.startsWith(workspacePrefix))
      return value === null ? useDefault : scopeLabels[value as NotificationTaskScope]
    if (key === cadenceKey) return cadenceLabels[value as NotificationDigestCadence]
    if (key === hourKey) return hourLabel(value as number)
    if (key === scopeKey) return scopeLabels[value as NotificationTaskScope]
    return modeLabels[value as NotificationMode]
  }

  const fieldLabel = (key: FieldKey) => {
    if (key.startsWith(workspacePrefix)) return `Task scope in ${workspaceName(key.slice(workspacePrefix.length))}`
    if (key === cadenceKey) return 'Digest frequency'
    if (key === hourKey) return 'Digest hour'
    if (key === scopeKey) return 'Default task scope'
    return categoryLabels[key.slice('categories.'.length) as NotificationCategory]
  }

  // Each edit that differs from S, with the value S holds now. "Changed in
  // both places" marks a field that S changed after the draft started.
  const differences = draft
    ? [...draft.edits.entries()]
        .filter(
          ([key]) => !(key.startsWith(workspacePrefix) && unavailable.includes(key.slice(workspacePrefix.length))),
        )
        .filter(([key, value]) => value !== fieldValue(server, key))
        .map(([key, value]) => ({
          key,
          label: fieldLabel(key),
          current: describe(key, fieldValue(server, key)),
          mine: describe(key, value),
          both: fieldValue(draft.base, key) !== fieldValue(server, key),
        }))
    : []

  const select = (key: FieldKey, label: string, options: Array<{ value: string; label: string }>, hint?: string) => {
    const controlID = `${id}-${key}`
    const value = shown(key)
    return (
      <div className="grid gap-1.5 sm:grid-cols-[minmax(0,1fr)_13rem] sm:items-center sm:gap-4">
        <div className="min-w-0">
          <label htmlFor={controlID} className="block break-words text-sm font-medium text-foreground">
            {label}
          </label>
          {hint && <p className="text-xs leading-5 text-muted">{hint}</p>}
        </div>
        <Select
          id={controlID}
          value={value === null ? '' : String(value)}
          disabled={busy}
          onChange={(event) => {
            const raw = event.target.value
            edit(key, key === hourKey ? Number(raw) : raw === '' ? null : raw)
          }}
        >
          {options.map((option) => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </Select>
      </div>
    )
  }

  return (
    <CardFrame id={id} saved={server.saved}>
      {!server.mail_configured && (
        <p className="rounded-md border border-attention/40 bg-attention-soft/30 p-3 text-sm leading-6 text-foreground">
          Conveyor does not send email on this server. You can still save your notification settings.
        </p>
      )}

      {(readFailed || needsRead) && (!conflict || conflict.read === 'ready') && (
        <div className="space-y-2" role="alert">
          {needsRead && <p className="text-sm text-failure">{needsRead}</p>}
          {readError && <p className="text-sm text-failure">{readError}</p>}
          <Button
            type="button"
            variant="secondary"
            size="sm"
            disabled={query.isFetching || reading || busy}
            onClick={() => void readAgain()}
          >
            Read settings again
          </Button>
        </div>
      )}

      {reviewing && draft && (
        <section
          aria-label="Review your changes"
          className="space-y-3 rounded-md border border-attention/40 bg-attention-soft/30 p-3"
        >
          <p className="text-sm font-medium text-foreground" role="alert">
            {conflict?.message ?? 'Your notification settings changed elsewhere. Review your changes, then save again.'}
          </p>
          {conflict?.read === 'reading' && (
            <p className="text-sm text-muted" role="status">
              Loading your current settings…
            </p>
          )}
          {conflict && (conflict.read === 'failed' || conflict.read === 'stale') && (
            <div className="space-y-2">
              <p className="text-sm text-failure">
                {conflict.read === 'failed'
                  ? 'Conveyor could not read your current settings. Your changes are still here.'
                  : 'Conveyor did not get settings newer than the refused save. Read your settings again before you save.'}
              </p>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={query.isFetching || reading || busy}
                onClick={() => void readAfterRefusal()}
              >
                Read settings again
              </Button>
            </div>
          )}
          {(!conflict || conflictReady) &&
            (differences.length > 0 ? (
              <>
                <p className="text-sm leading-6 text-muted">
                  The form shows your current settings with your changes. Check each change, then save.
                </p>
                <ul className="space-y-2 text-sm" aria-label="Your changes">
                  {differences.map((difference) => (
                    <li key={difference.key} className="min-w-0 break-words">
                      <span className="font-medium text-foreground">{difference.label}</span>
                      {difference.both && (
                        <Badge variant="attention" className="ml-2">
                          Changed in both places
                        </Badge>
                      )}
                      <span className="block text-muted">
                        Current setting: {difference.current}. Your change: {difference.mine}.
                      </span>
                    </li>
                  ))}
                </ul>
              </>
            ) : (
              <p className="text-sm leading-6 text-muted">
                Your changes match the current settings. Discard changes to close this notice.
              </p>
            ))}
        </section>
      )}

      <form
        aria-label="Edit notification settings"
        className="space-y-6"
        onSubmit={(event) => {
          event.preventDefault()
          submit()
        }}
      >
        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold text-foreground">Categories</legend>
          <p className="text-sm leading-6 text-muted">Choose how Conveyor tells you about each kind of event.</p>
          {notificationCategoryKeys.map((category) => (
            <div key={category}>
              {select(
                categoryKey(category),
                categoryLabels[category],
                notificationModes.map((mode) => ({ value: mode, label: modeLabels[mode] })),
                categoryHints[category],
              )}
            </div>
          ))}
        </fieldset>

        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold text-foreground">Digest</legend>
          <p className="text-sm leading-6 text-muted">A digest collects events into one email.</p>
          {select(
            cadenceKey,
            'Frequency',
            notificationDigestCadences.map((cadence) => ({ value: cadence, label: cadenceLabels[cadence] })),
          )}
          {shown(cadenceKey) === 'daily' &&
            select(
              hourKey,
              'Hour',
              digestHours.map((hour) => ({ value: String(hour), label: hourLabel(hour) })),
            )}
        </fieldset>

        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold text-foreground">Task scope</legend>
          <p className="text-sm leading-6 text-muted">
            Task scope applies to approvals, failures, and completions. It does not apply to proposals, feedback, or
            Forum.
          </p>
          <p className="text-sm leading-6 text-muted">
            Subscribed tasks sends updates only for tasks you subscribe to.
          </p>
          <p className="text-sm leading-6 text-muted">
            All tasks sends updates for every task in the workspace unless you unsubscribe from it.
          </p>
          {select(
            scopeKey,
            'Default',
            notificationTaskScopes.map((scope) => ({ value: scope, label: scopeLabels[scope] })),
          )}
          <div className="space-y-3">
            <h4 className="text-sm font-medium text-foreground">Workspace overrides</h4>
            {server.workspaces.length === 0 ? (
              <p className="text-sm text-muted">You are not a member of any workspace.</p>
            ) : (
              server.workspaces.map((workspace) => (
                <div key={workspace.id}>
                  {select(workspaceKey(workspace.id), workspace.name || workspace.id, [
                    { value: '', label: useDefault },
                    ...notificationTaskScopes.map((scope) => ({ value: scope, label: scopeLabels[scope] })),
                  ])}
                </div>
              ))
            )}
          </div>
        </fieldset>

        {!server.saved && (
          <section aria-label="Defaults until you save" className="space-y-2 rounded-md border border-border p-3">
            <h4 className="text-sm font-medium text-foreground">Defaults until you save</h4>
            <p className="text-sm leading-6 text-muted">
              Until you save, each workspace uses the defaults for your role there. When you save, one choice for each
              category applies in all workspaces.
            </p>
            {server.workspaces.length > 0 && (
              <dl className="space-y-2 text-sm">
                {server.workspaces.map((workspace) => (
                  <div key={workspace.id} className="min-w-0">
                    <dt className="break-words font-medium text-foreground">{workspace.name || workspace.id}</dt>
                    <dd className="break-words text-muted">
                      {notificationCategoryKeys
                        .map(
                          (category) =>
                            `${categoryLabels[category]}: ${modeLabels[workspace.effective_categories[category]]}`,
                        )
                        .join(', ')}
                    </dd>
                  </div>
                ))}
              </dl>
            )}
          </section>
        )}

        {unavailable.length > 0 && (
          <div className="space-y-2" role="alert">
            <p className="break-words text-sm text-failure">
              You can no longer view {unavailable.map(workspaceName).join(', ')}. Remove your change for it before you
              save.
            </p>
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={busy}
              onClick={() => removeUnavailable(unavailable)}
            >
              Remove unavailable edits
            </Button>
          </div>
        )}

        {invalid && (
          <p className="text-sm text-failure" role="alert">
            {invalid}
          </p>
        )}

        <div className="flex flex-wrap items-center gap-2 border-t border-border pt-4">
          <Button type="submit" disabled={saveDisabled}>
            {busy ? 'Saving…' : reviewing ? 'Save reviewed changes' : 'Save notification settings'}
          </Button>
          {(draft || conflict) && (
            <Button type="button" variant="secondary" disabled={busy} onClick={discard}>
              Discard changes
            </Button>
          )}
        </div>
      </form>

      {status && (
        <p className={`text-sm ${status.failed ? 'text-failure' : 'text-positive'}`} role="status">
          {status.text}
        </p>
      )}
    </CardFrame>
  )
}

// The card's heading and its account-wide note. The badge shows only after a
// read says that the person never saved a set.
function CardFrame({ id, saved, children }: { id: string; saved: boolean | null; children: ReactNode }) {
  return (
    <section aria-labelledby={`${id}-title`} className="min-w-0 space-y-4 p-4">
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
        <Bell className="size-4 shrink-0 text-faint" aria-hidden="true" />
        <h3 id={`${id}-title`} className="text-sm font-medium text-foreground">
          Email notifications
        </h3>
        {saved === false && <Badge variant="outline">Not saved yet</Badge>}
      </div>
      <p className="text-sm leading-6 text-muted">
        <span className="font-medium text-foreground">These settings apply across all workspaces.</span> Conveyor emails
        you about events in the workspaces that you can view.
      </p>
      {children}
    </section>
  )
}
