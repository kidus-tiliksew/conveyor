import { RefreshCw } from 'lucide-react'
import { handoffText } from '../../../lib/interview'
import type { InterviewRecord } from '../../../lib/types'
import { Button } from '../../ui/button'
import { CopyButton } from '../../ui/copy-button'

/** Moves the same draft to a person's agent. The page reads the draft again only when the person asks. */
export function Handoff({
  record,
  loading,
  blocked,
  onRefresh,
}: {
  record: InterviewRecord
  loading: boolean
  /** A newer draft would replace text that is not saved yet. */
  blocked: boolean
  onRefresh: () => void
}) {
  const text = handoffText(window.location.origin, record.workspace_id, record.id, record.state)
  return (
    <section aria-label="Continue with your agent" className="rounded-lg border border-border bg-card shadow-xs">
      <div className="flex items-center justify-between gap-2 border-b border-border px-4 py-2">
        <p className="text-sm font-medium">Give this to your agent</p>
        <CopyButton value={text} label="Copy the instruction" showLabel />
      </div>
      <pre className="px-4 py-3 font-sans text-sm leading-6 whitespace-pre-wrap text-muted wrap-anywhere">{text}</pre>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2 border-t border-border px-4 py-3">
        <Button variant="secondary" disabled={loading || blocked} onClick={onRefresh}>
          <RefreshCw className={loading ? 'motion-safe:animate-spin' : undefined} />
          {loading ? 'Loading' : 'Show what the agent saved'}
        </Button>
        <p className="min-w-0 flex-1 basis-48 text-xs leading-5 text-muted">
          {blocked
            ? 'Save or clear the text that you entered first.'
            : 'Your agent saves to this same draft. This page does not update by itself.'}
        </p>
      </div>
    </section>
  )
}
