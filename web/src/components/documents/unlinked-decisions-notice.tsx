import { Link } from '@tanstack/react-router'
import { TriangleAlert } from 'lucide-react'
import type { ArchivedSystemDesign } from '../../lib/types'

export function hasDecisionLinkAdvice(archived: ArchivedSystemDesign) {
  return Boolean(archived.unlinked_decision_ids?.length || archived.decision_links_unchecked)
}

// The archive is already done when this shows, so the notice offers no act and
// asks for no answer.
export function UnlinkedDecisionsNotice({
  workspace,
  archived,
}: {
  workspace: string
  archived: ArchivedSystemDesign
}) {
  const ids = archived.unlinked_decision_ids ?? []
  return (
    <div className="mb-4 flex gap-3 rounded-lg border border-attention/40 bg-attention-soft/50 px-4 py-3 text-sm">
      <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0 text-attention" />
      <div className="min-w-0">
        <p className="font-medium">This design is archived.</p>
        {ids.length > 0 ? (
          <>
            <p className="mt-1 text-muted">
              It cites {ids.length === 1 ? 'an active decision' : `${ids.length} active decisions`} with no link to a
              requirement or a code path:
            </p>
            <ul className="mt-2 flex flex-wrap gap-x-3 gap-y-1" aria-label="Decisions with no link">
              {ids.map((id) => (
                <li key={id}>
                  <Link
                    to="/w/$workspaceId/decisions/$decisionId"
                    params={{ workspaceId: workspace, decisionId: id }}
                    className="font-mono text-primary hover:underline"
                  >
                    {id}
                  </Link>
                </li>
              ))}
            </ul>
          </>
        ) : (
          <p className="mt-1 text-muted">
            Conveyor could not check the decisions that it cites. Some of them can lack a link to a requirement or a
            code path.
          </p>
        )}
      </div>
    </div>
  )
}
