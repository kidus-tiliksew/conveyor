import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { acknowledgeStaleContext, fetchTaskStaleContext } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { ActivityItem, StaleContextChange } from '../../lib/types'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'

const kindLabels: Record<StaleContextChange['kind'], string> = {
  requirement: 'Requirement',
  system_design: 'System Design',
  decision: 'Decision',
}

// One change in plain words, as the command line and the claim refusal say it.
export function describeStaleChange(change: StaleContextChange) {
  const label = kindLabels[change.kind] ?? change.kind
  if (change.reason === 'retired') return `${label} ${change.id} was retired.`
  if (change.reason === 'superseded') return `${label} ${change.id} was replaced by ${change.superseded_by}.`
  return `${label} ${change.id} moved from version ${change.pinned_version ?? 0} to version ${change.current_version ?? 0}.`
}

function useTaskStaleContext(item: ActivityItem) {
  const { workspace } = useWorkspaceSelection()
  // A new task state, order, or event gives the read a new key, so a claim,
  // an acknowledgement, or a plan attach reads it again.
  return useQuery({
    queryKey: [
      'task-stale',
      workspace,
      item.task.id,
      item.task.state,
      item.work_orders?.length ?? 0,
      item.events?.length ?? 0,
    ],
    queryFn: ({ signal }) => fetchTaskStaleContext(workspace, item.task.id, signal),
    staleTime: 5_000,
  })
}

// The badge beside the task status while the task is stale.
export function StaleContextBadge({ item }: { item: ActivityItem }) {
  const { data } = useTaskStaleContext(item)
  if (!data?.stale_context) return null
  return <Badge variant="attention">Stale context</Badge>
}

// The notice lists each changed document or decision and, for a person who
// may decide gates, offers to accept the confirmed versions after a preview.
// The server decides who may clear it and refuses an older revision.
export function StaleContextNotice({ item }: { item: ActivityItem }) {
  const { workspace } = useWorkspaceSelection()
  const canOperate = useWorkspaceCapability('operate_gates')
  const queryClient = useQueryClient()
  const { data } = useTaskStaleContext(item)
  const [open, setOpen] = useState(false)
  const stale = data?.stale_context
  const mutation = useMutation({
    mutationFn: (revision: string) => acknowledgeStaleContext(workspace, item.task.id, revision),
    onSuccess: () => setOpen(false),
    // A success and a refused older revision both read the task again, so the
    // notice shows what the server holds now.
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: ['task-stale', workspace, item.task.id] })
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
      void queryClient.invalidateQueries({ queryKey: ['task'] })
    },
  })
  if (!stale) {
    const claim = data?.stale_context_at_claim
    if (!claim) return null
    return (
      <section aria-label="Changes at claim" className="my-3 rounded-md border border-border p-3 text-sm">
        <p className="font-medium">Documents or decisions changed before the first claim</p>
        <p className="mt-1 text-muted">The claim went ahead with a warning. The agent received these changes.</p>
        <ul className="mt-2 list-disc space-y-1 pl-5">
          {claim.changes.map((change) => (
            <li key={`${change.kind}:${change.id}`}>{describeStaleChange(change)}</li>
          ))}
        </ul>
      </section>
    )
  }
  const policy =
    stale.policy === 'block'
      ? 'This workspace blocks claims until a person accepts the changes.'
      : 'A claim will still go ahead, and the agent will receive these changes.'
  return (
    <section
      aria-label="Stale context"
      className="my-3 rounded-md border border-attention/40 bg-attention-soft/40 p-3 text-sm"
    >
      <p className="font-medium">Documents or decisions changed</p>
      <p className="mt-1 text-muted">This task was written against older versions. {policy}</p>
      <ul className="mt-2 list-disc space-y-1 pl-5">
        {stale.changes.map((change) => (
          <li key={`${change.kind}:${change.id}`}>{describeStaleChange(change)}</li>
        ))}
      </ul>
      {canOperate ? (
        <div className="mt-3 flex flex-wrap items-center gap-2">
          <Button size="sm" variant="secondary" onClick={() => setOpen(true)}>
            Accept the changes
          </Button>
          <span className="text-xs text-muted">You can also attach a replacement plan.</span>
        </div>
      ) : (
        <p className="mt-3 text-xs text-muted">A person who may decide gates can accept the changes.</p>
      )}
      {mutation.error != null && !open && <p className="mt-2 text-sm text-failure">{errorMessage(mutation.error)}</p>}
      {open && (
        <Dialog label="Accept the changes" onClose={() => !mutation.isPending && setOpen(false)}>
          <div className="border-b border-border px-5 py-4">
            <h2 className="font-semibold">Accept the changes?</h2>
            <p className="mt-1 text-sm leading-6 text-muted">
              The task will use the current confirmed versions. A retired document stays on the task as retired.
            </p>
          </div>
          <div className="space-y-4 px-5 py-4">
            <ul className="list-disc space-y-1 pl-5 text-sm">
              {stale.changes.map((change) => (
                <li key={`${change.kind}:${change.id}`}>{describeStaleChange(change)}</li>
              ))}
            </ul>
            {mutation.error != null && <p className="text-sm text-failure">{errorMessage(mutation.error)}</p>}
            <div className="flex justify-end gap-2">
              <Button variant="secondary" onClick={() => setOpen(false)} disabled={mutation.isPending}>
                Keep as is
              </Button>
              <Button onClick={() => mutation.mutate(stale.revision)} disabled={mutation.isPending}>
                {mutation.isPending ? 'Accepting…' : 'Accept the changes'}
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </section>
  )
}
