import { Link } from '@tanstack/react-router'
import type { Decision, DecisionParty } from '../../lib/types'
import { actorName } from '../../lib/utils'
import { useWorkspaceMembers, useWorkspaceSelection } from '../app-shell'
import {
  decisionAuthor,
  decisionLifecycle,
  decisionOwner,
  decisionScope,
  formatDecisionDate,
  recordedTime,
  waitsForMerge,
} from './decision-model'

const partyLabels: Record<DecisionParty, string> = { human: 'a person', factory: 'the factory' }

/** What the decision does now. A recorded proposal never reads as in force. */
export function decisionEffect(decision: Decision) {
  const lifecycle = decisionLifecycle(decision)
  if (lifecycle === 'active') return 'In force now'
  if (lifecycle === 'lapsed') return 'Not in force'
  return waitsForMerge(decision) ? 'Not in force until its task merges' : 'Not in force until a person confirms it'
}

// The scope items a list row shows before it counts the rest.
const rowScopeLimit = 2

/** Who wrote and owns the decision, its effect, and what it governs, on one list row. */
export function DecisionRowMetadata({ decision }: { decision: Decision }) {
  const author = decisionAuthor(decision)
  const owner = decisionOwner(decision)
  const scope = decisionScope(decision)
  return (
    <p className="mt-1 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
      <span>
        {author === owner ? `Written and owned by ${partyLabels[author]}` : `Written by ${partyLabels[author]}`}
      </span>
      {author !== owner && <span>Owned by {partyLabels[owner]}</span>}
      <span>{decisionEffect(decision)}</span>
      {scope.length === 0 ? (
        <span>Names no requirement or path</span>
      ) : (
        <span className="min-w-0 break-words [overflow-wrap:anywhere]">
          Governs{' '}
          {scope.slice(0, rowScopeLimit).map((item, index) => (
            <span key={`${item.repository ?? ''}:${item.value}`}>
              {index > 0 && ', '}
              <span className="font-mono">{item.repository ? `${item.repository}: ${item.value}` : item.value}</span>
            </span>
          ))}
          {scope.length > rowScopeLimit && ` and ${scope.length - rowScopeLimit} more`}
        </span>
      )}
    </p>
  )
}

/** The same facts on the decision's own page, with every link and the adoption record. */
export function DecisionMetadata({ decision }: { decision: Decision }) {
  const { workspace } = useWorkspaceSelection()
  const { data: members = [] } = useWorkspaceMembers()
  const author = decisionAuthor(decision)
  const owner = decisionOwner(decision)
  const adoptedAt = recordedTime(decision.adopted_at)
  const requirements = decision.requirement_ids ?? []
  const governs = (decision.governs ?? []).filter((scope) => scope.paths?.length)
  const row = 'grid gap-x-4 gap-y-0.5 px-4 py-2.5 sm:grid-cols-[8rem_minmax(0,1fr)]'
  return (
    <section aria-label="Authorship and scope" className="mt-6">
      <dl className="divide-y divide-border rounded-lg border border-border text-sm leading-6">
        <div className={row}>
          <dt className="text-muted">Written by</dt>
          <dd>{sentence(partyLabels[author])}</dd>
        </div>
        <div className={row}>
          <dt className="text-muted">Owned by</dt>
          <dd>
            {sentence(partyLabels[owner])}
            {decision.adopted_by && (
              <span className="block text-muted [overflow-wrap:anywhere]">
                Adopted from the factory by {actorName(decision.adopted_by, members)}
                {adoptedAt && (
                  <>
                    {' on '}
                    <time dateTime={adoptedAt}>{formatDecisionDate(adoptedAt)}</time>
                  </>
                )}
              </span>
            )}
          </dd>
        </div>
        <div className={row}>
          <dt className="text-muted">Effect</dt>
          <dd>{decisionEffect(decision)}</dd>
        </div>
        <div className={row}>
          <dt className="text-muted">Governs</dt>
          <dd className="min-w-0">
            {requirements.length === 0 && governs.length === 0 && (
              <span className="text-muted">This decision names no requirement or code path.</span>
            )}
            {requirements.length > 0 && (
              <ul aria-label="Governed requirements">
                {requirements.map((id) => (
                  <li key={id} className="[overflow-wrap:anywhere]">
                    <Link
                      to="/w/$workspaceId/requirements"
                      params={{ workspaceId: workspace }}
                      search={{ requirement: id }}
                      className="font-mono text-[13px] text-primary hover:underline"
                    >
                      {id}
                    </Link>
                  </li>
                ))}
              </ul>
            )}
            {governs.map((scope) => (
              <div key={scope.repository} className="mt-1 first:mt-0">
                <p className="text-muted [overflow-wrap:anywhere]">Paths in {scope.repository}</p>
                <ul aria-label={`Governed paths in ${scope.repository}`}>
                  {scope.paths.map((path) => (
                    <li key={path} className="font-mono text-[13px] [overflow-wrap:anywhere]">
                      {path}
                    </li>
                  ))}
                </ul>
              </div>
            ))}
          </dd>
        </div>
      </dl>
    </section>
  )
}

function sentence(text: string) {
  return text.charAt(0).toUpperCase() + text.slice(1)
}
