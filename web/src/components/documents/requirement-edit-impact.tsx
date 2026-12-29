import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { RotateCcw } from 'lucide-react'
import { useEffect, useId, useMemo } from 'react'
import { fetchDecisions, fetchRequirement, fetchRequirementInsightDocuments } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { requirementImpactQueryKey } from '../../lib/query-keys'
import { decisionSummary } from '../task/task-decisions'
import { Button } from '../ui/button'
import { InlineMarkdown } from '../ui/markdown-prose'
import { Skeleton } from '../ui/skeleton'
import { type RequirementText, requirementImpact } from './requirement-impact-model'

export interface RequirementEdit {
  workspace: string
  id: string
  // The confirmed version that the person sees as current.
  base: number
  // A pending version, or the text of a draft that nobody sent yet.
  candidate: { version: number } | { draft: RequirementText }
  // The pending version that a confirm makes current first, when it confirms
  // more than one. The preview then compares the candidate with that version.
  after?: number
  // Both texts, from a surface that already follows the document and shows
  // them. Without it the preview reads the document itself, so it also finds a
  // version that changed. A confirm always leaves it out.
  shown?: { before: RequirementText; after: RequirementText }
}

/**
 * Reads what an edit can touch. `fresh` is true only when every read answered
 * for exactly this confirmed version and this candidate, so a confirm that
 * waits for it never follows a preview of another text. The reads do not depend
 * on a draft's words: each render compares the current draft again.
 */
export function useRequirementEditImpact(
  { workspace, id, base, candidate, after: predecessor, shown }: RequirementEdit,
  enabled = true,
) {
  const version = 'version' in candidate ? candidate.version : undefined
  const draft = 'draft' in candidate ? candidate.draft : undefined
  const read = useQuery({
    queryKey: [
      ...requirementImpactQueryKey(workspace, id, base, version ?? 'draft'),
      predecessor ?? null,
      Boolean(shown),
    ],
    queryFn: async ({ signal }) => {
      const [document, associations, decisions] = await Promise.allSettled([
        shown ? undefined : fetchRequirement(id, workspace, signal),
        fetchRequirementInsightDocuments(workspace, id, signal),
        fetchDecisions(workspace, signal),
      ])
      if (document.status === 'rejected') throw document.reason
      const lists =
        associations.status === 'fulfilled' &&
        Array.isArray(associations.value?.decisions) &&
        Array.isArray(associations.value?.acceptance_criteria)
      return {
        document: document.value,
        associations: lists ? associations.value : undefined,
        decisions: decisions.status === 'fulfilled' ? decisions.value : undefined,
      }
    },
    enabled: enabled && Boolean(workspace && id),
    // An earlier answer never stands in for this preview.
    staleTime: 0,
    gcTime: 0,
    refetchOnWindowFocus: false,
  })
  // A retry that runs or failed leaves the earlier answer in place, and that
  // answer is not what the person asked for.
  const answer = read.isError || read.isFetching ? undefined : read.data
  const current = answer?.document?.current_version
  const pendingVersion = (number: number | undefined) =>
    answer?.document?.pending_versions?.find((pending) => pending.version === number)
  const before = shown?.before ?? (predecessor === undefined ? current : pendingVersion(predecessor))
  const after = shown?.after ?? draft ?? pendingVersion(version)
  const stale =
    answer !== undefined && !shown && ((current?.version ?? 0) !== base || before === undefined || after === undefined)
  const impact = useMemo(
    () =>
      answer && before && after && !stale
        ? requirementImpact(id, before, after, answer.associations, answer.decisions, decisionSummary)
        : undefined,
    [answer, before, after, stale, id],
  )
  const unread = Boolean(impact && !(answer?.associations && answer.decisions))
  const unreadable = Boolean(impact?.unreadable)
  const partial = unread || unreadable
  return {
    impact,
    stale,
    partial,
    unread,
    fresh: Boolean(impact) && !partial,
    loading: read.isFetching,
    error: read.isError && !read.isFetching ? errorMessage(read.error, 'Could not read this requirement.') : undefined,
    retry: () => void read.refetch(),
  }
}

type Reading = ReturnType<typeof useRequirementEditImpact>

/**
 * What an edit can touch, for a person who proposes or decides it. It is the
 * same section on every surface. It has no control that changes a record.
 */
export function RequirementEditImpact({
  reading,
  workspace,
  className = '',
}: {
  reading: Reading
  workspace: string
  className?: string
}) {
  const heading = useId()
  const { impact, stale, partial, unread, loading, error, retry } = reading
  const state = loading ? 'loading' : error ? 'failed' : stale ? 'stale' : partial ? 'partial' : 'ready'
  return (
    <section
      aria-labelledby={heading}
      aria-busy={loading}
      data-edit-impact={state}
      className={`min-w-0 rounded-lg border border-border bg-card px-4 py-3.5 text-sm ${className}`}
    >
      <h3 id={heading} className="font-semibold">
        What this edit affects
      </h3>
      <p className="mt-0.5 text-xs leading-5 text-muted">
        This is a preview. Conveyor creates no task from it, now or when the edit is confirmed.
      </p>
      {loading && <Skeleton className="mt-3 h-20" />}
      {!loading && (error || stale || partial) && (
        <div
          role="status"
          className="mt-3 flex flex-wrap items-center gap-2 rounded-md bg-attention-soft px-3 py-2 leading-6"
        >
          <span className="min-w-0 flex-1 basis-48 break-words">
            {error
              ? `The effects of this edit are not known, because the read failed. ${error}`
              : stale
                ? 'This requirement changed, so this preview does not apply. Close this and review the current version.'
                : unread
                  ? 'This list is not complete, because a part of the read failed. More decisions or tasks can be affected.'
                  : 'This list is not complete, because the statements in the text cannot be read here. Check the conveyor:requirements block.'}
          </span>
          {(error || unread) && (
            <Button type="button" size="sm" variant="secondary" onClick={retry}>
              <RotateCcw aria-hidden /> Try again
            </Button>
          )}
        </div>
      )}
      {!loading && impact && (
        <div className="mt-3 space-y-4">
          <div className="min-w-0">
            <h4 className="text-xs font-medium text-muted">Affected decisions</h4>
            {impact.decisions.length === 0 ? (
              <p className="mt-1">
                {partial ? 'None found in the part that loaded.' : 'No decision names or governs it.'}
              </p>
            ) : (
              <ul className="mt-1 divide-y divide-border">
                {impact.decisions.map((decision) => (
                  <li key={decision.id} className="min-w-0 py-2 first:pt-0 last:pb-0">
                    <p className="break-words leading-6">
                      {decision.summary && <InlineMarkdown>{decision.summary}</InlineMarkdown>}{' '}
                      <Link
                        to="/w/$workspaceId/decisions/$decisionId"
                        params={{ workspaceId: workspace, decisionId: decision.id }}
                        target="_blank"
                        className="whitespace-nowrap font-medium text-primary hover:underline"
                      >
                        {decision.id}
                      </Link>
                    </p>
                    <p className="text-xs leading-5 text-muted">
                      {decision.possible && 'Possible effect. '}
                      {decision.waits && 'Not in force yet. '}
                      {decision.reasons.join(' ')}
                    </p>
                  </li>
                ))}
              </ul>
            )}
          </div>
          <div className="min-w-0">
            <h4 className="text-xs font-medium text-muted">Suggested follow-up work, not filed</h4>
            {impact.unreadable && <p className="mt-1">The changed statements and criteria are not known.</p>}
            {impact.work.length === 0 && !impact.unreadable ? (
              <p className="mt-1">
                {impact.textOnly
                  ? 'No statement or criterion changed, only the text around them.'
                  : 'No statement or criterion changed.'}
              </p>
            ) : (
              <ul className="mt-1 list-disc space-y-1 pl-5 leading-6">
                {impact.work.map((item) => (
                  <li key={item.key} className="break-words">
                    {item.text}
                    {item.taskIds.length > 0 && (
                      <span className="text-xs text-muted">
                        {' '}
                        Tasks that cite it:{' '}
                        {item.taskIds.map((taskId, index) => (
                          <span key={taskId}>
                            {index > 0 && ', '}
                            <Link
                              to="/w/$workspaceId/tasks/$taskId/full"
                              params={{ workspaceId: workspace, taskId }}
                              target="_blank"
                              className="whitespace-nowrap text-primary hover:underline"
                            >
                              {taskId}
                            </Link>
                          </span>
                        ))}
                        .
                      </span>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        </div>
      )}
    </section>
  )
}

/** The section with its own read, for a surface that shows one edit. */
export function RequirementEditImpactPreview({
  edit,
  onFresh,
  className,
}: {
  edit: RequirementEdit
  // Runs with true once the preview is fresh, and with false when it is not.
  onFresh?: (fresh: boolean) => void
  className?: string
}) {
  const reading = useRequirementEditImpact(edit)
  const { fresh } = reading
  useEffect(() => onFresh?.(fresh), [fresh, onFresh])
  return <RequirementEditImpact reading={reading} workspace={edit.workspace} className={className} />
}
