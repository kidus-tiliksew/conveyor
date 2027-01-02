import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { fetchDecisions } from '../../lib/api'
import { decisionsQueryKey } from '../../lib/query-keys'
import type { Decision } from '../../lib/types'
import { useWorkspaceSelection } from '../app-shell'
import { decisionEffect } from '../decisions/decision-metadata'
import { decisionHeadline, sortDecisions } from '../decisions/decision-model'
import { Button } from '../ui/button'
import { InlineMarkdown } from '../ui/markdown-prose'
import { SectionHeading } from './section-heading'

/** The server fills an older record's summary, so the fallback is for a server that does not. */
export function decisionSummary(decision: Decision) {
  return decision.summary?.trim() || decisionHeadline(decision.statement)
}

/**
 * The engineering decisions that this task recorded, in plain words. It is a
 * record to read: it offers no act, and it never says that a decision waits for
 * the reader. The next action above it is the one place that asks for something.
 */
export function TaskDecisions({ taskId }: { taskId: string }) {
  const { workspace } = useWorkspaceSelection()
  // The server selects the task's decisions, so opening a task reads only
  // those rows and never pages through the whole workspace list.
  const { data, isError, isFetching, refetch } = useQuery({
    queryKey: decisionsQueryKey(workspace, taskId),
    queryFn: ({ signal }) => fetchDecisions(workspace, signal, { originTaskId: taskId }),
    enabled: Boolean(workspace),
    // The change stream reads the list again, so stepping through tasks does not.
    staleTime: 60_000,
  })
  const decisions = sortDecisions(data ?? [])
  // Most tasks record no decision, and then there is nothing to show. A failed
  // read must not look like that.
  if (decisions.length === 0 && !isError) return null
  return (
    <section aria-label="Engineering decisions" className="min-w-0 rounded-lg border border-border bg-card px-3 py-3">
      <SectionHeading count={isError ? undefined : decisions.length}>Engineering decisions</SectionHeading>
      {isError && (
        <div className="mt-2 flex flex-wrap items-center justify-between gap-2 text-sm text-muted">
          <p>
            {decisions.length > 0
              ? 'The newest decisions did not load, so this list can be old.'
              : 'The decisions of this task did not load.'}
          </p>
          <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
            Try again
          </Button>
        </div>
      )}
      <ul className="mt-2 divide-y divide-border">
        {decisions.map((decision) => (
          <li key={decision.id} className="min-w-0 py-2 first:pt-0 last:pb-0">
            <p className="break-words text-sm leading-6">
              <InlineMarkdown>{decisionSummary(decision)}</InlineMarkdown>
            </p>
            <p className="mt-0.5 flex flex-wrap items-center gap-x-2 text-xs text-muted">
              <span>{decisionEffect(decision)}</span>
              <Link
                to="/w/$workspaceId/decisions/$decisionId"
                params={{ workspaceId: workspace, decisionId: decision.id }}
                className="font-medium text-primary hover:underline"
              >
                Read decision {decision.id}
              </Link>
            </p>
          </li>
        ))}
      </ul>
    </section>
  )
}
