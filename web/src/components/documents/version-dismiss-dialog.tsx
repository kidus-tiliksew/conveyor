import { X } from 'lucide-react'
import { useId, useState } from 'react'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { dismissalArchiveConsequence } from './document-review'

const noteLimit = 2000

// The optional note of an act that dismisses versions. The limit counts code
// points, as the server does, so an emoji counts once and is never cut in half.
export function DismissalNoteField({
  label,
  value,
  onChange,
  disabled,
}: {
  label: string
  value: string
  onChange: (note: string) => void
  disabled: boolean
}) {
  const counterId = useId()
  return (
    <>
      <label className="block text-sm font-medium">
        {label}
        <span className="ml-1 font-normal text-muted">(optional)</span>
        <textarea
          className="mt-2 min-h-24 w-full rounded-md border border-border bg-card p-3 text-sm"
          value={value}
          onChange={(event) => onChange(Array.from(event.target.value).slice(0, noteLimit).join(''))}
          disabled={disabled}
          aria-describedby={counterId}
        />
      </label>
      <p id={counterId} className="text-xs text-muted">
        {Array.from(value).length} / {noteLimit} characters
      </p>
    </>
  )
}

export function VersionDismissDialog({
  documentTitle,
  archivesDocument = false,
  version,
  pending,
  dismissDisabled = false,
  error,
  onCancel,
  onConfirm,
}: {
  documentTitle: string
  archivesDocument?: boolean
  version: number
  // A dismissal is being sent, which locks the whole dialog.
  pending: boolean
  // The person cannot dismiss yet, but can still write the note or cancel.
  dismissDisabled?: boolean
  error?: string
  onCancel: () => void
  onConfirm: (note: string) => void
}) {
  const [note, setNote] = useState('')
  return (
    <Dialog label={`Dismiss version ${version} of ${documentTitle}`} onClose={() => !pending && onCancel()}>
      <div className="border-b border-border px-5 py-4">
        <h2 className="font-semibold">Dismiss version {version}?</h2>
        <p className="mt-1 text-sm text-muted">{documentTitle}</p>
      </div>
      <div className="space-y-4 px-5 py-4">
        <p className="text-sm leading-6 text-muted">
          This version's content will stay in version history, but it cannot be confirmed later.
        </p>
        {archivesDocument && <p className="text-sm leading-6 text-muted">{dismissalArchiveConsequence}</p>}
        <DismissalNoteField label="Why are you dismissing this?" value={note} onChange={setNote} disabled={pending} />
        {error && <p className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">{error}</p>}
        <div className="flex justify-end gap-2">
          <Button variant="secondary" disabled={pending} onClick={onCancel}>
            Cancel
          </Button>
          <Button variant="destructive" disabled={pending || dismissDisabled} onClick={() => onConfirm(note)}>
            <X /> {pending ? 'Dismissing…' : `Dismiss version ${version}`}
          </Button>
        </div>
      </div>
    </Dialog>
  )
}
