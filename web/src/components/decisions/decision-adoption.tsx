import { useMutation, useQueryClient } from '@tanstack/react-query'
import { adoptDecision } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { decisionsQueryKey } from '../../lib/query-keys'
import type { Decision } from '../../lib/types'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { canBeAdopted, waitsForMerge } from './decision-model'

/**
 * Lets a person with `confirm_documents` take ownership of a factory decision.
 * The server judges the act again. The page shows the record that the server
 * returns, and a refusal stays visible after the list reloads.
 */
export function DecisionAdoption({ decision }: { decision: Decision }) {
  const { workspace } = useWorkspaceSelection()
  const canConfirm = useWorkspaceCapability('confirm_documents')
  const client = useQueryClient()
  const adopt = useMutation({
    mutationFn: (target: { workspace: string; id: string }) => adoptDecision(target.workspace, target.id),
    onSuccess: async (adopted, target) => {
      const key = decisionsQueryKey(target.workspace)
      // A read that started before the act can hold the old owner.
      await client.cancelQueries({ queryKey: key })
      client.setQueryData<Decision[]>(key, (list) => list?.map((item) => (item.id === adopted.id ? adopted : item)))
    },
    onSettled: (_data, _error, target) =>
      Promise.all([
        client.invalidateQueries({ queryKey: decisionsQueryKey(target.workspace) }),
        client.invalidateQueries({ queryKey: ['decision', target.workspace, target.id] }),
      ]),
  })
  const offered = canConfirm && canBeAdopted(decision)
  if (!offered && !adopt.error && !adopt.isSuccess) return null
  return (
    <section aria-label="Adoption" className="mt-5 rounded-lg border border-border bg-surface/60 px-4 py-3 text-sm">
      {offered && (
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center">
          <div className="min-w-0 flex-1">
            <p>
              Adopt this decision to make it human-owned. The factory then cannot replace it without a person. The
              record still names the factory as the author.
            </p>
            {waitsForMerge(decision) && (
              <p className="mt-1 text-muted">
                Adoption does not put the decision in force. It takes effect only when its task merges.
              </p>
            )}
          </div>
          <Button
            className="self-start pointer-coarse:h-10 sm:self-center"
            disabled={adopt.isPending}
            onClick={() => adopt.mutate({ workspace, id: decision.id })}
          >
            {adopt.isPending ? 'Adopting…' : 'Adopt decision'}
          </Button>
        </div>
      )}
      {adopt.error && (
        <p role="alert" className={`text-failure [overflow-wrap:anywhere] ${offered ? 'mt-2' : ''}`}>
          {errorMessage(adopt.error, 'Could not adopt this decision.')}
        </p>
      )}
      {adopt.isSuccess && !offered && <p role="status">A person owns this decision now.</p>}
    </section>
  )
}
