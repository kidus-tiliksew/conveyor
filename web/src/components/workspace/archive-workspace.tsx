import { useQuery, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useCallback, useEffect, useId, useRef, useState } from 'react'
import { fetchWorkspaceArchivePreview, fetchWorkspaces, type WorkspaceArchiveResult } from '../../lib/api'
import type { WorkspaceArchivePreview } from '../../lib/types'
import { rereadWorkspaces, useWorkspaceSelection } from '../app-shell'
import { withQuerySignal } from '../task/use-task-detail'
import { Button } from '../ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'
import { CopyButton } from '../ui/copy-button'
import { Dialog } from '../ui/dialog'
import { Input, Textarea } from '../ui/input'

const countsChanged = 'The counts changed. Check the new counts.'
const nameChanged = 'The workspace name changed. Type the new name.'
const requestRefused = 'Conveyor cannot accept this request. Check the workspace name.'

const blockedText = {
  name: 'Conveyor cannot load the workspace name. Try again.',
  counts: 'Conveyor cannot show the counts. Try again.',
}

// The server's own text never shows. A lost answer is no refusal, because the
// workspace can be archived already.
function failureText(result: Exclude<WorkspaceArchiveResult, { kind: 'archived' }>) {
  if (result.kind === 'refused') {
    if (result.status === 401) return 'Your session ended. Sign in again.'
    if (result.status === 403) return 'Conveyor could not verify your request. Reload the page.'
    if (result.status === 404) return 'Conveyor cannot find this workspace or you no longer have access.'
    if (result.status === 400 || result.status === 413) return requestRefused
    if (result.status >= 500) return 'Conveyor could not archive this workspace. Try again.'
  }
  return 'Conveyor did not confirm the archive. Reload the page to check.'
}

// The address of this page is the server's address, so the command is right
// whatever server the person's command line uses. A shell reads the brackets
// of an IPv6 address as a pattern, so such an address is quoted.
function restoreCommand(workspace: string) {
  const { origin } = window.location
  const server = /^[\w./:-]+$/.test(origin) ? origin : `'${origin}'`
  return `conveyor --server ${server} workspace restore ${workspace}`
}

/**
 * The archive of one workspace, for a person who manages it. It is an act of
 * its own and not a setting. The caller renders it only with the permission and
 * keys it by workspace, so losing either one closes the dialog.
 */
export function ArchiveWorkspace({ workspace, saving }: { workspace: string; saving: boolean }) {
  const { data: workspaces } = useQuery({ queryKey: ['workspaces'], queryFn: fetchWorkspaces })
  const [open, setOpen] = useState(false)
  const name = workspaces?.find((item) => item.id === workspace)?.name
  if (!name) return null
  return (
    <Card className="mt-8">
      <CardHeader>
        <CardTitle>Archive workspace</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-muted">This action does not save your edits.</p>
        <Button variant="destructive" disabled={saving} onClick={() => setOpen(true)}>
          Archive workspace
        </Button>
      </CardContent>
      {open && <ArchiveWorkspaceDialog workspace={workspace} name={name} onClose={() => setOpen(false)} />}
    </Card>
  )
}

// Only `ready` lets a person confirm. `blocked` names the read that failed, and
// Retry repeats it.
type Check = 'running' | 'ready' | keyof typeof blockedText

function ArchiveWorkspaceDialog({
  workspace,
  name,
  onClose,
}: {
  workspace: string
  name: string
  onClose: () => void
}) {
  const queryClient = useQueryClient()
  const { archiveWorkspace, mayArchive } = useWorkspaceSelection()
  const inputId = useId()
  const formRef = useRef<HTMLFormElement>(null)
  const [typed, setTyped] = useState('')
  const [counts, setCounts] = useState<WorkspaceArchivePreview>()
  const [check, setCheck] = useState<Check>('running')
  const [notice, setNotice] = useState('')
  const [failure, setFailure] = useState('')
  const [sending, setSending] = useState(false)
  // Set in the same turn as the press, so a second press cannot pass before
  // the first one renders.
  const busy = useRef(false)
  // The checks end with the dialog. An answer that comes later changes nothing.
  const scope = useRef(new AbortController())

  // The press that waits for its last count check. An edit or a rename ends it,
  // also when the field shows the right name again afterwards.
  const confirmation = useRef<symbol>(undefined)

  const type = (text: string) => {
    confirmation.current = undefined
    setTyped(text)
  }
  const forgetTyped = () => type('')
  const nameField = () => formRef.current?.querySelector<HTMLInputElement>('input, textarea')
  // A press can remove or disable its own button, which drops the focus.
  const focusInput = () => nameField()?.focus()

  // A name typed for the old name confirms nothing about the new one.
  const [shownName, setShownName] = useState(name)
  if (shownName !== name) {
    setShownName(name)
    forgetTyped()
    setFailure('')
    setNotice(nameChanged)
  }

  // Both counts leave together when they cannot be read, so no old number
  // stands beside a failure.
  const readCounts = useCallback(async () => {
    const { signal } = scope.current
    setCheck('running')
    try {
      const next = await withQuerySignal({ signal }, (current) => fetchWorkspaceArchivePreview(workspace, current))
      if (signal.aborted) return undefined
      setCounts(next)
      setCheck('ready')
      return next
    } catch {
      if (signal.aborted) return undefined
      setCounts(undefined)
      setCheck('counts')
      return undefined
    }
  }, [workspace])

  // Reads the name from the live list and then the counts. Returns the name.
  const readNameAndCounts = async () => {
    const { signal } = scope.current
    setCheck('running')
    let current: string | undefined
    try {
      const list = await rereadWorkspaces(queryClient)
      current = list.find((item) => item.id === workspace)?.name
    } catch {
      if (!signal.aborted) setCheck('name')
      return undefined
    }
    if (!signal.aborted) await readCounts()
    return current
  }

  useEffect(() => {
    const controller = new AbortController()
    scope.current = controller
    void readCounts()
    return () => controller.abort()
  }, [readCounts])

  const confirms = typed === name

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (busy.current || check !== 'ready' || !counts || !confirms) return
    busy.current = true
    const pressed = Symbol('confirmation')
    confirmation.current = pressed
    const { signal } = scope.current
    setNotice('')
    setFailure('')
    try {
      const latest = await readCounts()
      if (!latest) return
      if (latest.unfinished_tasks !== counts.unfinished_tasks || latest.live_claims !== counts.live_claims) {
        setNotice((shown) => shown || countsChanged)
        return
      }
      // The check took time, so everything that the write rests on is looked at
      // once more. Nothing waits between here and the request.
      if (confirmation.current !== pressed) return
      if (nameField()?.value !== name) return
      if (!mayArchive(workspace, name)) return
      setSending(true)
      const result = await archiveWorkspace(workspace, name)
      if (signal.aborted || result.kind === 'archived') return
      setSending(false)
      if (result.kind === 'refused' && result.status === 400 && result.code === 'workspace_name_mismatch') {
        forgetTyped()
        if ((await readNameAndCounts()) === name) setFailure(requestRefused)
      } else {
        setFailure(failureText(result))
      }
    } finally {
      busy.current = false
      if (!signal.aborted) focusInput()
    }
  }

  // A request that is on its way cannot be called back, so the dialog stays
  // until the answer is here.
  const close = () => {
    if (!sending) onClose()
  }

  const field = {
    id: inputId,
    value: typed,
    readOnly: sending,
    autoComplete: 'off',
    autoCapitalize: 'none',
    spellCheck: false,
    onChange: (event: { target: { value: string } }) => type(event.target.value),
  }
  const command = restoreCommand(workspace)
  const blocked = check === 'name' || check === 'counts' ? check : undefined
  const alert = blocked ? blockedText[blocked] : failure
  return (
    <Dialog label={`Archive ${name}?`} onClose={close}>
      <div className="border-b border-border px-5 py-4">
        <h2 className="whitespace-pre-wrap text-base font-semibold tracking-tight wrap-anywhere">Archive {name}?</h2>
      </div>
      <div className="space-y-4 px-5 py-4 text-sm">
        <p>
          This workspace will disappear for everyone. All work in it will stop. Conveyor will delete nothing. You will
          lose unsaved edits.
        </p>
        <div role="status" className="space-y-1">
          {counts && (
            <>
              <p>Unfinished tasks: {counts.unfinished_tasks}</p>
              <p>Live claims (work agents hold now): {counts.live_claims}</p>
            </>
          )}
          {check === 'running' && <p className="text-muted">Checking the counts…</p>}
          {notice && <p className="text-attention">{notice}</p>}
        </div>
        <div>
          <p>To restore this workspace, run this command:</p>
          <div className="mt-1.5 flex items-start gap-1 rounded-md border border-border bg-card py-1 pl-3 pr-1">
            <code className="min-w-0 flex-1 select-text py-1.5 font-mono text-xs wrap-anywhere">{command}</code>
            <CopyButton value={command} label="Copy restore command" />
          </div>
        </div>
        <form ref={formRef} className="space-y-4" onSubmit={(event) => void submit(event)}>
          <label className="block" htmlFor={inputId}>
            <span className="mb-1.5 block whitespace-pre-wrap wrap-anywhere">
              Type the workspace name exactly: <span className="font-medium">{name}</span>
            </span>
            {/* A one-line field drops line breaks, and the server allows them in a name. */}
            {name.includes('\n') ? <Textarea {...field} /> : <Input {...field} />}
          </label>
          {alert && (
            <div
              role="alert"
              className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-md bg-failure-soft px-3 py-2 text-failure"
            >
              <p className="min-w-0 flex-1 basis-48">{alert}</p>
              {blocked && (
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  onClick={() => {
                    focusInput()
                    void (blocked === 'name' ? readNameAndCounts() : readCounts())
                  }}
                >
                  Retry
                </Button>
              )}
            </div>
          )}
          <div className="flex justify-end gap-2 border-t border-border pt-4">
            <Button type="button" variant="secondary" disabled={sending} onClick={close}>
              Cancel
            </Button>
            <Button type="submit" variant="danger" disabled={sending || check !== 'ready' || !confirms}>
              {sending ? 'Archiving…' : 'Archive workspace'}
            </Button>
          </div>
        </form>
      </div>
    </Dialog>
  )
}
