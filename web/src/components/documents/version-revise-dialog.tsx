import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useId, useState } from 'react'
import {
  confirmRequirementVersion,
  confirmSystemDesignVersion,
  fetchRequirement,
  fetchSystemDesign,
  proposeRequirementVersion,
  proposeSystemDesignVersion,
} from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { RequirementMetadata } from '../../lib/types'
import { useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { RequirementEditImpact, useRequirementEditImpact } from './requirement-edit-impact'
import { RequirementPlacementChange } from './requirement-placement'
import { VersionDiff } from './version-diff'

export type ReviseTarget = { id: string; title: string; tier: 'requirement' | 'system_design'; version: number }

// component-web-document-surfaces (presentation) and component-document-corpus
// (proposal semantics); req-260810-23b69f AC-1.2 and AC-1.3.
export function VersionReviseDialog({ target, onClose }: { target: ReviseTarget; onClose: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const view = useQuery({
    queryKey: ['revise-version', workspace, target.tier, target.id, target.version],
    queryFn: async () => {
      const document = await (target.tier === 'requirement'
        ? fetchRequirement(target.id, workspace)
        : fetchSystemDesign(target.id, workspace))
      const pending = document.pending_versions.find((version) => version.version === target.version)
      if (!pending)
        throw new Error('This version is no longer pending. Close this dialog and review the document again.')
      return { pending, current: document.current_version }
    },
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  if (!view.data)
    return (
      <Dialog label={`Revise version ${target.version} of ${target.title}`} onClose={onClose}>
        <div className="space-y-4 p-5">
          <p>{view.error ? errorMessage(view.error) : 'Loading proposal…'}</p>
          <Button variant="secondary" onClick={onClose}>
            Close
          </Button>
        </div>
      </Dialog>
    )
  return <ReviseEditor target={target} initial={view.data} onClose={onClose} />
}

type Revision = RequirementMetadata & {
  parent_id?: string
  version: number
  content: string
  origin: string
  origin_task_id?: string
  origin_session_id?: string
}

// The server fills an absent field from the confirmed version, not from the
// proposal under revision. Stating each value keeps a proposed move, its links
// and its format, also when the value is empty.
function placementOf(pending: Revision) {
  return {
    parent_id: pending.parent_id ?? '',
    format: pending.format,
    related_requirement_ids: pending.related_requirement_ids ?? [],
    legacy_replacements: pending.legacy_replacements ?? [],
  }
}

function ReviseEditor({
  target,
  initial,
  onClose,
}: {
  target: ReviseTarget
  initial: { pending: Revision; current?: Revision }
  onClose: () => void
}) {
  // Keep the reviewed base and edits stable across query refreshes.
  const [snapshot] = useState(initial)
  const [note, setNote] = useState('')
  const noteCounterId = useId()
  const [content, setContent] = useState(snapshot.pending.content)
  const [proposedVersion, setProposedVersion] = useState<number | null>(null)
  const [phase, setPhase] = useState('Proposing…')
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  // The first version of a requirement changes no confirmed text, and a design
  // has no preview.
  const reviewed = target.tier === 'requirement' && Boolean(snapshot.current)
  const edited = reviewed && content !== snapshot.current?.content
  const impact = useRequirementEditImpact(
    { workspace, id: target.id, base: snapshot.current?.version ?? 0, candidate: { draft: { content } } },
    reviewed && proposedVersion === null,
  )
  const submit = useMutation({
    mutationFn: async () => {
      setPhase('Proposing…')
      const proposed = await (target.tier === 'requirement'
        ? proposeRequirementVersion(workspace, target.id, content, placementOf(snapshot.pending))
        : proposeSystemDesignVersion(workspace, target.id, content))
      setProposedVersion(proposed.version)
      setPhase('Confirming…')
      try {
        const expected = snapshot.current?.version ?? 0
        await (target.tier === 'requirement'
          ? confirmRequirementVersion(workspace, target.id, proposed.version, expected, note)
          : confirmSystemDesignVersion(workspace, target.id, proposed.version, expected, note))
      } catch (error) {
        throw new Error(
          `Version ${proposed.version} was proposed, but confirmation failed. It remains pending. Close this dialog and review that version on the document or queue before confirming again. ${errorMessage(error)}`,
        )
      }
    },
    onSuccess: onClose,
    onSettled: async () => {
      await Promise.all(
        [
          'revise-version',
          'pending-proposals',
          'activity',
          'task',
          'document-events',
          'workspace',
          'requirements',
          'requirement',
          'requirement-versions',
          'system-designs',
          'system-design',
          'system-design-versions',
        ].map((key) => client.invalidateQueries({ queryKey: [key, workspace] })),
      )
    },
  })
  const origin = snapshot.pending.origin_task_id
    ? `task ${snapshot.pending.origin_task_id}`
    : snapshot.pending.origin_session_id
      ? `planning session ${snapshot.pending.origin_session_id}`
      : snapshot.pending.origin
  return (
    <Dialog
      label={`Revise version ${target.version} of ${target.title}`}
      className="max-w-4xl"
      onClose={() => !submit.isPending && onClose()}
    >
      <div className="border-b border-border px-5 py-4">
        <h2 className="font-semibold">
          Revise version {target.version} of {target.title}
        </h2>
        <p className="mt-1 text-sm text-muted">
          {target.tier === 'requirement' ? 'Requirement' : 'System Design'} · Origin: {origin}
        </p>
      </div>
      <form
        className="space-y-4 p-5"
        onSubmit={(event) => {
          event.preventDefault()
          if (!submit.isPending && proposedVersion === null && (!edited || impact.fresh)) submit.mutate()
        }}
      >
        <label className="block text-sm font-medium">
          Proposal content
          <textarea
            className="mt-2 min-h-48 w-full rounded-md border border-border bg-card p-3 font-mono text-sm"
            value={content}
            onChange={(event) => setContent(event.target.value)}
            readOnly={submit.isPending || proposedVersion !== null}
          />
        </label>
        {target.tier === 'requirement' && (
          <RequirementPlacementChange before={snapshot.current} after={snapshot.pending} />
        )}
        <div className="max-h-80 overflow-auto rounded-lg border border-border p-3">
          <VersionDiff
            bounded
            left={{
              content: snapshot.current?.content ?? '',
              label: snapshot.current ? `Confirmed v${snapshot.current.version}` : 'No confirmed version',
            }}
            right={{ content, label: 'Edited proposal' }}
          />
        </div>
        {edited && proposedVersion === null && <RequirementEditImpact reading={impact} workspace={workspace} />}
        <p className="text-sm text-muted">
          Submitting proposes a new version and confirms it. Earlier pending versions will be dismissed.
        </p>
        <label className="block text-sm font-medium">
          What was wrong with the original?
          <span className="ml-1 font-normal text-muted">(optional)</span>
          <textarea
            className="mt-2 min-h-24 w-full rounded-md border border-border bg-card p-3 text-sm"
            value={note}
            onChange={(event) => setNote(Array.from(event.target.value).slice(0, 2000).join(''))}
            disabled={submit.isPending || proposedVersion !== null}
            aria-describedby={noteCounterId}
          />
        </label>
        <p id={noteCounterId} className="text-xs text-muted">
          {Array.from(note).length} / 2000 characters
        </p>
        {submit.error && (
          <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
            {errorMessage(submit.error)}
          </p>
        )}
        <div className="sticky bottom-0 -mx-5 -mb-5 flex justify-end gap-2 border-t border-border bg-background px-5 py-3">
          <Button type="button" variant="secondary" disabled={submit.isPending} onClick={onClose}>
            {proposedVersion === null ? 'Cancel' : 'Close'}
          </Button>
          <Button
            type="submit"
            disabled={submit.isPending || proposedVersion !== null || !content.trim() || (edited && !impact.fresh)}
          >
            {submit.isPending ? phase : 'Propose and confirm'}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
