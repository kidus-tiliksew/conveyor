import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { ChevronDown, ChevronUp, FileText, Target, X } from 'lucide-react'
import { useId, useState } from 'react'
import { updateTaskContext } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { TaskContext, TaskContextProposal, TaskState } from '../../lib/types'
import { cn } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { SuccessorLinks } from '../documents/successor-links'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Disclosure } from '../ui/disclosure'
import { KindLabel, SectionHeading } from './section-heading'

// The task's pinned authority: the confirmed outcomes and technical guidance
// the factory serves to this task's sessions. Rows, not prose — the link is
// the point and the version pin is the caveat. The rows start closed; earlier
// suggestions keep their own card.
export function TaskContextCard({
  taskId,
  taskState,
  context,
  compact = false,
}: {
  taskId: string
  taskState: TaskState
  context?: TaskContext
  // The full route's inspector: rows drop their kind label and the Remove
  // control shows only its icon (component-web-task-surfaces, Task detail).
  compact?: boolean
}) {
  const canOperate = useWorkspaceCapability('operate_gates')
  const canRemove = canOperate && taskState !== 'merged' && taskState !== 'closed'
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const [selected, setSelected] = useState<{
    id: string
    title: string
    version: number
    kind: 'requirement_ids' | 'system_design_ids'
  } | null>(null)
  const removal = useMutation({
    mutationFn: (document: NonNullable<typeof selected>) =>
      updateTaskContext(workspace, taskId, { add: {}, remove: { [document.kind]: [document.id] } }),
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ['task', workspace, taskId] }),
        client.invalidateQueries({ queryKey: ['activity'] }),
      ])
      setSelected(null)
    },
  })
  const removeControl = (
    item: { id: string; title: string; version: number },
    kind: 'requirement_ids' | 'system_design_ids',
  ) =>
    canRemove && (
      <Button
        size="sm"
        variant="ghost"
        aria-label={`Remove context ${item.title}`}
        disabled={removal.isPending}
        onClick={() => {
          removal.reset()
          setSelected({ ...item, kind })
        }}
      >
        {/* Its aria-label names the document; below sm the icon alone leaves
            the row's ID room on the line beside it. */}
        <X /> <span className={compact ? 'sr-only' : 'max-sm:sr-only'}>Remove</span>
      </Button>
    )
  const [open, setOpen] = useState(false)
  const rowsId = useId()
  const requirements = context?.requirements ?? []
  const designs = context?.designs ?? []
  const proposals = context?.proposals ?? []
  if (requirements.length === 0 && designs.length === 0 && proposals.length === 0) return null
  return (
    <div className="space-y-3">
      {(requirements.length > 0 || designs.length > 0) && (
        <section aria-label="Attached context" className="rounded-lg border border-border bg-card">
          {/* Closed until opened, headed by its counts of outcomes and
              guidance (component-web-task-surfaces invariant 78; DEC-192). The
              parent keys the card by workspace and task, so another task
              starts closed. */}
          <button
            type="button"
            aria-expanded={open}
            aria-controls={rowsId}
            onClick={() => setOpen((value) => !value)}
            className={cn(
              'flex w-full min-w-0 items-center gap-2 rounded-lg px-4 py-3 text-left hover:bg-surface focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary',
              open && 'rounded-b-none border-b border-border',
            )}
          >
            {open ? (
              <ChevronUp aria-hidden className="size-3.5 shrink-0 text-faint" />
            ) : (
              <ChevronDown aria-hidden className="size-3.5 shrink-0 text-faint" />
            )}
            <SectionHeading as="span">Context</SectionHeading>
            <span className="min-w-0 truncate text-xs text-muted" data-context-counts>
              {contextCounts(requirements.length, designs.length)}
            </span>
          </button>
          <ul id={rowsId} hidden={!open} className="px-2 py-1.5">
            {requirements.map((item) => (
              <ContextRow
                key={item.id}
                kind="Outcome"
                compact={compact}
                version={item.version}
                action={removeControl(item, 'requirement_ids')}
              >
                <Link
                  to="/w/$workspaceId/requirements"
                  params={{ workspaceId: workspace }}
                  search={{ requirement: item.id }}
                  aria-label={`${item.title} (${item.id})`}
                  className="truncate text-foreground hover:text-primary hover:underline focus-visible:text-primary"
                >
                  {item.title}
                </Link>
                {item.archived && (
                  <Disclosure
                    content={item.superseded_by?.length ? <SuccessorLinks ids={item.superseded_by} compact /> : null}
                    contentClassName="mt-1 max-w-80 text-inherit"
                  >
                    <Badge variant="outline">Archived</Badge>
                  </Disclosure>
                )}
              </ContextRow>
            ))}
            {designs.map((item) => (
              <ContextRow
                key={item.id}
                kind="Guidance"
                compact={compact}
                version={item.version}
                action={removeControl(item, 'system_design_ids')}
              >
                <Link
                  to="/w/$workspaceId/system-design"
                  params={{ workspaceId: workspace }}
                  search={{ document: item.id }}
                  aria-label={`${item.title} (${item.id})`}
                  className="truncate text-foreground hover:text-primary hover:underline focus-visible:text-primary"
                >
                  {item.title}
                </Link>
                {item.archived && (
                  <Disclosure
                    content={item.superseded_by?.length ? <SuccessorLinks ids={item.superseded_by} compact /> : null}
                    contentClassName="mt-1 max-w-80 text-inherit"
                  >
                    <Badge variant="outline">Archived</Badge>
                  </Disclosure>
                )}
              </ContextRow>
            ))}
          </ul>
        </section>
      )}
      {selected && canRemove && (
        <Dialog label="Remove task context" onClose={() => !removal.isPending && setSelected(null)}>
          <div className="border-b border-border px-5 py-4">
            <h2 className="font-semibold">Remove this context document?</h2>
            <p className="mt-1 text-sm leading-6 text-muted">
              {selected.title} · v{selected.version}
            </p>
            <p className="mt-1 text-sm leading-6 text-muted">
              This removes the attachment from this task. The document and task history remain readable.
            </p>
          </div>
          <div className="space-y-4 px-5 py-4">
            {removal.error && (
              <p className="text-sm text-failure">{errorMessage(removal.error, 'Could not remove context.')}</p>
            )}
            <div className="flex justify-end gap-2">
              <Button variant="secondary" disabled={removal.isPending} onClick={() => setSelected(null)}>
                Cancel
              </Button>
              <Button variant="destructive" disabled={removal.isPending} onClick={() => removal.mutate(selected)}>
                {removal.isPending ? 'Removing…' : 'Remove context'}
              </Button>
            </div>
          </div>
        </Dialog>
      )}
      {proposals.length > 0 && <SuggestedContextCard proposals={proposals} />}
    </div>
  )
}

// Historical pending proposals stay readable here. New triage and planning
// attachments do not create them. An operator decides a remaining row with
// the CLI, not from this card (component-task-lifecycle invariant 49).
function SuggestedContextCard({ proposals }: { proposals: TaskContextProposal[] }) {
  const { workspace } = useWorkspaceSelection()
  return (
    <section aria-label="Earlier suggestions" className="min-w-0 rounded-lg border border-border bg-card">
      <div className="min-w-0 border-b border-border px-4 py-3">
        <SectionHeading count={proposals.length}>Earlier suggestions</SectionHeading>
        <p className="mt-0.5 min-w-0 whitespace-normal text-xs text-muted [overflow-wrap:anywhere]">
          Decide each earlier suggestion with conveyor task context confirm or dismiss.
        </p>
      </div>
      <ul className="divide-y divide-border">
        {proposals.map((proposal) => {
          const requirement = proposal.target_kind === 'requirement'
          const Icon = requirement ? Target : FileText
          return (
            // Icon in its own column so a long title wraps beside it, never
            // stranding the icon on a line of its own in a narrow inspector.
            <li
              key={`${proposal.target_kind}:${proposal.target_id}`}
              className="grid grid-cols-[0.875rem_minmax(0,1fr)] gap-x-2.5 px-4 py-3 text-sm"
            >
              <Icon
                aria-hidden
                className={requirement ? 'mt-0.5 size-3.5 text-primary' : 'mt-0.5 size-3.5 text-faint'}
              />
              <div className="min-w-0">
                {requirement ? (
                  <Link
                    to="/w/$workspaceId/requirements"
                    params={{ workspaceId: workspace }}
                    search={{ requirement: proposal.target_id }}
                    aria-label={`${proposal.target_title} (${proposal.target_id})`}
                    className="font-medium text-foreground [overflow-wrap:anywhere] hover:text-primary hover:underline"
                  >
                    {proposal.target_title}
                  </Link>
                ) : (
                  <Link
                    to="/w/$workspaceId/system-design"
                    params={{ workspaceId: workspace }}
                    search={{ document: proposal.target_id }}
                    aria-label={`${proposal.target_title} (${proposal.target_id})`}
                    className="font-medium text-foreground [overflow-wrap:anywhere] hover:text-primary hover:underline"
                  >
                    {proposal.target_title}
                  </Link>
                )}
                <p className="mt-0.5 flex flex-wrap gap-x-1.5">
                  <KindLabel>{requirement ? 'Outcome' : 'Guidance'}</KindLabel>
                  <KindLabel>· From {sourceLabel(proposal.source)}</KindLabel>
                </p>
                <p className="mt-1 text-sm leading-5 text-muted">{proposal.justification}</p>
              </div>
            </li>
          )
        })}
      </ul>
    </section>
  )
}

// "1 outcome · 2 guidance": the closed header names both counts.
function contextCounts(outcomes: number, guidance: number) {
  return `${outcomes} ${outcomes === 1 ? 'outcome' : 'outcomes'} · ${guidance} guidance`
}

function sourceLabel(source: TaskContextProposal['source']) {
  if (source === 'triage') return 'task intake'
  if (source === 'planning') return 'planning'
  return 'an operator'
}

function ContextRow({
  kind,
  compact,
  version,
  action,
  children,
}: {
  kind: 'Outcome' | 'Guidance'
  compact: boolean
  version: number
  action: React.ReactNode
  children: React.ReactNode
}) {
  const Icon = kind === 'Outcome' ? Target : FileText
  return (
    // One row: kind icon and label, the title, then the pinned version at the
    // end. Below sm the kind label drops and the row keeps one line.
    <li className="flex min-w-0 items-center gap-2.5 rounded-md px-2 py-1.5 text-sm hover:bg-surface">
      <Icon
        aria-hidden
        className={kind === 'Outcome' ? 'size-3.5 shrink-0 text-primary' : 'size-3.5 shrink-0 text-faint'}
      />
      {!compact && <KindLabel className="w-14 max-sm:hidden">{kind}</KindLabel>}
      <div className="flex min-w-0 flex-1 items-center gap-2">{children}</div>
      <span className="shrink-0 font-mono text-[11px] text-faint">v{version}</span>
      {action}
    </li>
  )
}
