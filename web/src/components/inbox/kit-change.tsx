import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { fetchVerificationKitChanges } from '../../lib/api'
import { errorSentence } from '../../lib/errors'
import { kitChangesQueryKey, taskDetailQueryKey } from '../../lib/query-keys'
import type { NextAction, VerificationKitChangeSummary } from '../../lib/types'
import { useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { nextActionQueryKey, nextActionsQueryKey } from './use-next-actions'

// The change to approved checks that the server's statement names, with the
// comparison that shows its exercises and files. The comparison counts only
// when it is of the same task, commits and digest. Until then `blocked` says
// why no decision can be sent, because a person must see what they decide on.
// Another kind of next action reads nothing.
export function useKitChange(taskId: string, action: NextAction) {
  const { workspace } = useWorkspaceSelection()
  const change = action.kind === 'kit_change' ? action.details?.kit_change : undefined
  const named = Boolean(change?.base_sha && change.head_sha && change.change_digest)
  const query = useQuery({
    queryKey: [...kitChangesQueryKey(workspace, taskId), change?.base_sha, change?.head_sha, change?.change_digest],
    queryFn: ({ signal }) => fetchVerificationKitChanges(workspace, taskId, signal),
    enabled: Boolean(workspace) && named,
  })
  const read = query.data
  const same =
    read !== undefined &&
    read.task_id === taskId &&
    read.base_sha === change?.base_sha &&
    read.head_sha === change?.head_sha &&
    read.change_digest === change?.change_digest
  const shown = same && !query.isError && read.state === 'approval_required' ? read : undefined
  let problem = ''
  if (action.kind === 'kit_change' && !shown) {
    if (!named) problem = 'Conveyor did not say which change waits for a decision.'
    else if (query.isError) problem = `Conveyor could not read the changed checks. ${errorSentence(query.error)}`
    // Another state than a waiting one explains itself in the server's words.
    else if (read && read.state !== 'approval_required')
      problem = read.message || 'This change does not wait for a decision now.'
    else if (read) problem = 'The changed checks are not the ones that this page names.'
  }
  return {
    change,
    shown,
    problem,
    loading: named && query.isPending,
    blocked: shown ? '' : problem ? 'Refresh the changed checks first.' : 'The changed checks are still loading.',
  }
}

function KitDetail({ kit }: { kit: VerificationKitChangeSummary }) {
  const lists = [
    ['Exercises', kit.exercises],
    ['Files', kit.paths],
    [
      'Changes',
      kit.changes.map(
        (change) =>
          `${change.kind.replaceAll('_', ' ')} ${change.name}: ${change.change}${change.renamed_to ? `, now ${change.renamed_to}` : ''}`,
      ),
    ],
  ] as const
  if (lists.every(([, values]) => values.length === 0)) return null
  return (
    <dl className="mt-1.5 space-y-1.5 text-xs">
      {lists
        .filter(([, values]) => values.length > 0)
        .map(([label, values]) => (
          <div key={label}>
            <dt className="text-muted">{label}</dt>
            <dd>
              <ul className="space-y-0.5 font-mono">
                {values.map((value) => (
                  <li key={value} className="[overflow-wrap:anywhere]">
                    {value}
                  </li>
                ))}
              </ul>
            </dd>
          </div>
        ))}
    </dl>
  )
}

// What a change to approved checks does, shown beside its two choices in the
// Inbox and on the task. The question and the sentences are the server's. Kit
// names, paths and changes come from a repository, so they render as text.
export function KitChangeImpact({ taskId, action }: { taskId: string; action: NextAction }) {
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const { change, shown, problem, loading } = useKitChange(taskId, action)
  const [refreshing, setRefreshing] = useState(false)
  if (action.kind !== 'kit_change') return null
  const names = [...new Set([...(change?.kits ?? []), ...(shown?.kits ?? []).map((kit) => kit.kit_id)])]
  const refresh = async () => {
    setRefreshing(true)
    try {
      // The statement is read first: a newer one names another change, which
      // then reads its own comparison.
      await client.invalidateQueries({ queryKey: nextActionQueryKey(workspace, taskId) })
      await Promise.all([
        client.invalidateQueries({ queryKey: kitChangesQueryKey(workspace, taskId) }),
        client.invalidateQueries({ queryKey: nextActionsQueryKey(workspace) }),
        client.invalidateQueries({ queryKey: taskDetailQueryKey(workspace, taskId) }),
      ])
    } finally {
      setRefreshing(false)
    }
  }
  return (
    <section aria-label="Changed checks" data-kit-change={change?.change_digest} className="min-w-0 space-y-3 text-sm">
      {action.question && <p className="break-words font-medium">{action.question}</p>}
      <ul aria-label="Affected kits" className="space-y-2">
        {names.map((name) => {
          const kit = shown?.kits.find((candidate) => candidate.kit_id === name)
          return (
            <li key={name} data-kit={name} className="min-w-0 rounded-lg border border-border px-3 py-2.5">
              <p className="break-all font-medium">{name}</p>
              {kit && <KitDetail kit={kit} />}
            </li>
          )
        })}
      </ul>
      {loading && (
        <p role="status" className="text-xs text-muted">
          Loading the changed checks…
        </p>
      )}
      {problem && (
        <div role="alert" data-kit-change-problem className="flex flex-wrap items-center gap-2 text-xs">
          <span className="min-w-0 text-failure">{problem}</span>
          <Button size="sm" variant="secondary" disabled={refreshing} onClick={() => void refresh()}>
            {refreshing ? 'Refreshing…' : 'Refresh'}
          </Button>
        </div>
      )}
      {change && (
        <dl className="grid gap-x-4 gap-y-1 text-xs sm:grid-cols-[auto_1fr]">
          {[
            ['Commit before the change', change.base_sha],
            ['Commit with the change', change.head_sha],
            ['Change digest', change.change_digest],
          ].map(([label, value]) => (
            <div key={label} className="contents">
              <dt className="text-muted">{label}</dt>
              <dd className="min-w-0 break-all font-mono max-sm:mb-1">{value}</dd>
            </div>
          ))}
        </dl>
      )}
      {action.if_ignored && <p className="text-xs text-muted">{action.if_ignored}</p>}
      {(action.details?.refusals ?? []).map((refusal) => (
        <p key={`${refusal.choice}:${refusal.text}`} className="break-words text-xs text-attention">
          {refusal.text}
        </p>
      ))}
    </section>
  )
}
