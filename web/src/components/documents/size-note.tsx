import { cn } from '../../lib/utils'

// The size note shows the sentences that the server's size measure returns
// for a pending requirement, System Design version, or decision, as the API
// returns them, one line each (req-short-documents REQ-3; DEC-188). It is a
// quiet note in the comparison caption style, not an attention signal, and it
// hides or disables no act. With no sentence, or from an older server that
// sends no list, it renders nothing.
// The New task form shows its description advice in the same note, under a
// label of its own, because a draft task is not a document.
export function SizeNote({
  warnings,
  className,
  label = 'Document size',
}: {
  warnings?: readonly string[]
  className?: string
  label?: string
}) {
  if (!warnings || warnings.length === 0) return null
  return (
    <div
      role="note"
      aria-label={label}
      data-size-note
      className={cn('mt-1 min-w-0 max-w-full space-y-0.5 text-xs text-muted [overflow-wrap:anywhere]', className)}
    >
      {warnings.map((sentence, index) => (
        <p key={`${index}:${sentence}`}>{sentence}</p>
      ))}
    </div>
  )
}

// A version's size sentences show only while it is pending: a confirmed,
// dismissed, or superseded version shows no note.
export function pendingSizeWarnings(
  version:
    | { confirmed: boolean; retired?: boolean; dismissed?: boolean; size_warnings?: readonly string[] }
    | undefined,
) {
  if (!version || version.confirmed || version.retired || version.dismissed) return undefined
  return version.size_warnings
}
