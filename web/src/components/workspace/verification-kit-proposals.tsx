import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { ArrowLeft, RefreshCw } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import { decideKitProposal, fetchKitProposal, fetchPendingKitProposals, JSONReadError } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { VerificationKitProposal, VerificationKitTarget } from '../../lib/types'
import { absoluteTime } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'
import { Textarea } from '../ui/input'

const pageSize = 25
const reasonLimit = 1000

const listKey = (workspace: string) => ['verification-kit-proposals', workspace] as const
const recordKey = (workspace: string, id: string) => ['verification-kit-proposal', workspace, id] as const

// The proposed verification kits that wait for a person. The list has its own
// reads, because a proposed kit can sit on a commit that no base branch holds
// and a person without settings rights can still decide it. Every text here
// comes from an agent or a repository, so it renders as plain text.
// The parent keys the component by workspace, so a selection, a reason or an
// error never moves to another workspace.
export function VerificationKitProposals({ workspace }: { workspace: string }) {
  const [offset, setOffset] = useState(0)
  const [selected, setSelected] = useState<string | null>(null)
  const returnTo = useRef<string | null>(null)
  const list = useRef<HTMLUListElement>(null)
  const title = useRef<HTMLDivElement>(null)
  const query = useQuery({
    queryKey: [...listKey(workspace), 'pending', offset],
    queryFn: ({ signal }) => fetchPendingKitProposals(workspace, { limit: pageSize, offset }, signal),
    enabled: Boolean(workspace),
  })
  const items = query.data?.items ?? []
  const total = query.data?.total ?? 0
  // A decision can empty the last page, so the list moves back to the last page
  // that still holds a proposal.
  const overrun = query.data !== undefined && items.length === 0 && offset > 0
  useEffect(() => {
    if (overrun) setOffset(Math.min(offset - pageSize, Math.max(0, Math.ceil(total / pageSize) - 1) * pageSize))
  }, [overrun, offset, total])
  // Back gives the focus to the row that opened the record, or to the card when
  // the decision removed that row.
  useEffect(() => {
    if (selected || !returnTo.current) return
    const row = list.current?.querySelector<HTMLElement>(`[data-kit-proposal="${CSS.escape(returnTo.current)}"]`)
    ;(row ?? title.current)?.focus()
    returnTo.current = null
  }, [selected])
  return (
    <Card data-kit-proposals>
      <CardHeader>
        <div ref={title} tabIndex={-1} className="outline-none">
          <CardTitle>Proposed checks</CardTitle>
        </div>
        {!selected && (
          <Button
            size="sm"
            variant="secondary"
            onClick={() => void query.refetch()}
            disabled={query.isFetching}
            aria-label="Refresh proposed checks"
          >
            <RefreshCw className={query.isFetching ? 'animate-spin' : undefined} />
            Refresh
          </Button>
        )}
      </CardHeader>
      <CardContent className="space-y-3">
        {selected ? (
          <ProposalRecord
            key={selected}
            workspace={workspace}
            id={selected}
            onBack={() => {
              returnTo.current = selected
              setSelected(null)
            }}
          />
        ) : (
          <>
            <p className="text-xs text-faint">
              An agent proposes each verification kit, a set of checks, with a scenario and an expected result. A person
              approves or rejects it.
            </p>
            {query.isPending && <p className="text-sm text-muted">Loading proposed checks…</p>}
            {query.isError && (
              <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
                <span className="text-failure">{errorMessage(query.error, 'Could not load the proposed checks.')}</span>
                <Button size="sm" variant="secondary" disabled={query.isFetching} onClick={() => void query.refetch()}>
                  Try again
                </Button>
              </div>
            )}
            {query.isSuccess && total === 0 && (
              <p className="text-sm text-muted">No proposed checks wait for a decision.</p>
            )}
            {items.length > 0 && (
              <ul ref={list} className="divide-y divide-border rounded-lg border border-border">
                {items.map((item) => (
                  <li key={item.id}>
                    <button
                      type="button"
                      data-kit-proposal={item.id}
                      onClick={() => setSelected(item.id)}
                      className="block w-full min-w-0 px-4 py-3 text-left hover:bg-surface focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary"
                    >
                      <span className="flex min-w-0 flex-wrap items-baseline gap-x-2">
                        <span className="break-all text-sm font-medium">{item.kit_id}</span>
                        <span className="break-all text-xs text-faint">{item.repository}</span>
                      </span>
                      <span className="mt-0.5 line-clamp-2 break-words text-xs text-muted">{item.scenario}</span>
                    </button>
                  </li>
                ))}
              </ul>
            )}
            {(offset > 0 || total > pageSize) && (
              <nav
                aria-label="Pages of proposed checks"
                className="flex flex-wrap items-center gap-2 text-xs text-muted"
              >
                <span className="mr-auto">
                  {items.length > 0 ? `${offset + 1} to ${offset + items.length} of ${total}` : `${total} in total`}
                </span>
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={offset === 0}
                  onClick={() => setOffset(Math.max(0, offset - pageSize))}
                >
                  Previous
                </Button>
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={!query.data || offset + pageSize >= total}
                  onClick={() => setOffset(offset + pageSize)}
                >
                  Next
                </Button>
              </nav>
            )}
          </>
        )}
      </CardContent>
    </Card>
  )
}

function ProposalRecord({ workspace, id, onBack }: { workspace: string; id: string; onBack: () => void }) {
  const heading = useRef<HTMLHeadingElement>(null)
  useEffect(() => heading.current?.focus(), [])
  // A record can have been decided since the list was read, so opening it
  // always reads it again.
  const query = useQuery({
    queryKey: recordKey(workspace, id),
    queryFn: ({ signal }) => fetchKitProposal(workspace, id, signal),
    staleTime: 0,
    refetchOnMount: 'always',
  })
  const proposal = query.data
  return (
    <div data-kit-proposal-record={id} className="min-w-0 space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="ghost" onClick={onBack}>
          <ArrowLeft />
          All proposed checks
        </Button>
        <Button
          size="sm"
          variant="secondary"
          className="ml-auto"
          disabled={query.isFetching}
          onClick={() => void query.refetch()}
          aria-label="Refresh this proposal"
        >
          <RefreshCw className={query.isFetching ? 'animate-spin' : undefined} />
          Refresh
        </Button>
      </div>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <h3 ref={heading} tabIndex={-1} className="min-w-0 break-all text-base font-semibold outline-none">
          {proposal?.kit_id ?? 'Proposed check'}
        </h3>
        {proposal && <ProposalState proposal={proposal} />}
      </div>
      {query.isPending && <p className="text-sm text-muted">Loading this proposal…</p>}
      {query.isError && (
        <p role="alert" className="text-sm text-failure">
          {errorMessage(query.error, 'Could not load this proposal.')}
        </p>
      )}
      {proposal && (
        <>
          <ScenarioTexts proposal={proposal} />
          <Targets targets={proposal.targets} />
          <Origin proposal={proposal} />
          <Decision
            workspace={workspace}
            proposal={proposal}
            current={query.isSuccess && query.isFetchedAfterMount && !query.isFetching}
          />
        </>
      )}
    </div>
  )
}

function ProposalState({ proposal }: { proposal: VerificationKitProposal }) {
  if (proposal.state === 'pending') return <Badge variant="attention">Needs a decision</Badge>
  return proposal.state === 'approved' ? (
    <Badge variant="positive">Approved</Badge>
  ) : (
    <Badge variant="failure">Rejected</Badge>
  )
}

// The two texts that a person decides on, apart from each other.
function ScenarioTexts({ proposal }: { proposal: VerificationKitProposal }) {
  return (
    <div className="grid gap-3 md:grid-cols-2">
      {[
        ['Scenario', proposal.scenario],
        ['Expected result', proposal.expected_result],
      ].map(([label, text]) => (
        <section key={label} aria-label={label} className="min-w-0 rounded-lg border border-border px-4 py-3">
          <h4 className="text-xs font-semibold text-muted">{label}</h4>
          <p className="mt-1.5 whitespace-pre-wrap text-sm leading-6 [overflow-wrap:anywhere]">{text}</p>
        </section>
      ))}
    </div>
  )
}

function Targets({ targets }: { targets: VerificationKitTarget[] }) {
  const { workspace } = useWorkspaceSelection()
  const className = 'font-mono text-xs text-primary hover:underline break-all'
  return (
    <section aria-label="What it checks" className="min-w-0 space-y-1.5">
      <h4 className="text-xs font-semibold text-muted">What it checks</h4>
      <ul className="space-y-2">
        {targets.map((target) => (
          <li
            key={`${target.kind}-${target.document_id}-${target.acceptance_criterion_id ?? ''}-${target.version}`}
            className="min-w-0 text-sm"
          >
            {target.statement && <p className="[overflow-wrap:anywhere]">{target.statement}</p>}
            <p className="flex min-w-0 flex-wrap items-baseline gap-x-2 text-xs text-muted">
              <span className="min-w-0 break-words">{target.title}</span>
              {target.kind === 'system_design' ? (
                <Link
                  to="/w/$workspaceId/system-design"
                  params={{ workspaceId: workspace }}
                  search={{ document: target.document_id }}
                  className={className}
                >
                  {target.document_id}
                </Link>
              ) : (
                <Link
                  to="/w/$workspaceId/requirements"
                  params={{ workspaceId: workspace }}
                  search={{ requirement: target.document_id }}
                  className={className}
                >
                  {[target.document_id, target.acceptance_criterion_id].filter(Boolean).join(' ')}
                </Link>
              )}
              <span>version {target.version}</span>
            </p>
          </li>
        ))}
      </ul>
    </section>
  )
}

function Origin({ proposal }: { proposal: VerificationKitProposal }) {
  const rows = [
    ['Repository', proposal.repository],
    ['Commit', proposal.source_sha],
    ['Content digest', proposal.kit_digest],
    ['Proposed by', `${proposal.proposed_by} on ${absoluteTime(proposal.created_at)}`],
  ]
  return (
    <dl className="grid gap-x-4 gap-y-1.5 text-xs sm:grid-cols-[8rem_1fr]">
      {rows.map(([label, value]) => (
        <div key={label} className="contents">
          <dt className="text-faint">{label}</dt>
          <dd className="min-w-0 break-all text-muted">{value}</dd>
        </div>
      ))}
    </dl>
  )
}

const decisionNames = { approve: 'Approve scenario', reject: 'Reject scenario' } as const

// The choice shows only for a pending record that the latest read returned, and
// only while the latest permission read allows it. The server checks both again.
function Decision({
  workspace,
  proposal,
  current,
}: {
  workspace: string
  proposal: VerificationKitProposal
  current: boolean
}) {
  const client = useQueryClient()
  const allowed = useWorkspaceCapability('operate_gates')
  const [reason, setReason] = useState('')
  const reasonId = useId()
  const inFlight = useRef(false)
  const mutation = useMutation({
    mutationFn: ({ decision, digest, text }: { decision: 'approve' | 'reject'; digest: string; text: string }) =>
      decideKitProposal(workspace, proposal.id, {
        decision,
        kit_digest: digest,
        ...(text ? { reason: text } : {}),
      }),
    onSuccess: async (decided) => {
      setReason('')
      // A read that started before the decision must not bring the old state back.
      await client.cancelQueries({ queryKey: recordKey(workspace, proposal.id) })
      client.setQueryData(recordKey(workspace, proposal.id), decided)
    },
    // A refusal can mean that another person decided, and a lost answer can mean
    // that this decision counted. Either way the record is read again, and only a
    // new click sends a decision.
    onSettled: async () => {
      try {
        await Promise.all([
          client.invalidateQueries({ queryKey: recordKey(workspace, proposal.id) }),
          client.invalidateQueries({ queryKey: listKey(workspace) }),
          client.invalidateQueries({ queryKey: ['verification-kits', workspace] }),
        ])
      } finally {
        inFlight.current = false
      }
    },
  })
  const text = reason.trim()
  const over = [...text].length - reasonLimit
  const busy = mutation.isPending || !current
  const send = (decision: 'approve' | 'reject') => {
    if (inFlight.current || busy || over > 0) return
    inFlight.current = true
    mutation.mutate({ decision, digest: proposal.kit_digest, text })
  }
  const failure = mutation.error && (
    <p role="alert" className="text-sm text-failure">
      {mutation.error instanceof JSONReadError
        ? mutation.error.message
        : 'Conveyor did not answer, so the decision may not have been recorded. Check the state of this proposal.'}
    </p>
  )
  if (proposal.state !== 'pending') {
    return (
      <div className="space-y-2">
        {failure}
        <section
          aria-label="Recorded decision"
          data-kit-decision={proposal.state}
          role="status"
          className="rounded-lg border border-border bg-surface/40 px-4 py-3 text-sm"
        >
          <p className="break-words font-medium">
            {proposal.state === 'approved' ? 'Approved' : 'Rejected'}
            {proposal.decided_by ? ` by ${proposal.decided_by}` : ''}
            {proposal.decided_at ? ` on ${absoluteTime(proposal.decided_at)}` : ''}.
          </p>
          {proposal.decision_reason && (
            <p className="mt-1 whitespace-pre-wrap text-muted [overflow-wrap:anywhere]">{proposal.decision_reason}</p>
          )}
        </section>
      </div>
    )
  }
  return (
    <section aria-label="Your decision" className="space-y-3 border-t border-border pt-4">
      {failure}
      {allowed ? (
        <>
          <ul className="space-y-1 text-sm text-muted">
            <li>
              <span className="font-medium text-foreground">Approve:</span> Conveyor treats exactly this check as
              approved. A later change to it then needs its own approval.
            </li>
            <li>
              <span className="font-medium text-foreground">Reject:</span> The check stays unapproved, and an agent can
              propose another one.
            </li>
            <li>Neither choice accepts a task or a test result.</li>
          </ul>
          <div className="space-y-1">
            <label htmlFor={reasonId} className="block text-xs font-medium">
              Reason (optional)
            </label>
            <Textarea
              id={reasonId}
              className="min-h-16 text-sm"
              value={reason}
              disabled={mutation.isPending}
              aria-invalid={over > 0}
              onChange={(event) => setReason(event.target.value)}
            />
            {over > 0 && (
              <p role="alert" className="text-xs text-failure">
                The reason is {over} {over === 1 ? 'character' : 'characters'} over the limit of {reasonLimit}.
              </p>
            )}
          </div>
          <div className="flex flex-wrap gap-2">
            {(['approve', 'reject'] as const).map((decision) => (
              <Button
                key={decision}
                size="sm"
                variant="secondary"
                disabled={busy || over > 0}
                onClick={() => send(decision)}
              >
                {mutation.isPending && mutation.variables?.decision === decision
                  ? 'Recording…'
                  : decisionNames[decision]}
              </Button>
            ))}
          </div>
        </>
      ) : (
        <p className="text-sm text-muted">This proposal waits for a person who can decide at gates.</p>
      )}
    </section>
  )
}

// The scenario that a person approved for a kit of the registry, read when its
// row opens it.
export function ApprovedScenario({ proposalId }: { proposalId: string }) {
  const { workspace } = useWorkspaceSelection()
  const query = useQuery({
    queryKey: recordKey(workspace, proposalId),
    queryFn: ({ signal }) => fetchKitProposal(workspace, proposalId, signal),
  })
  return (
    <div className="pl-6 pt-2">
      {query.data ? (
        <ScenarioTexts proposal={query.data} />
      ) : query.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-xs">
          <span className="text-failure">{errorMessage(query.error, 'Could not load the approved scenario.')}</span>
          <Button size="sm" variant="secondary" disabled={query.isFetching} onClick={() => void query.refetch()}>
            Try again
          </Button>
        </div>
      ) : (
        <p className="text-xs text-muted">Loading the approved scenario…</p>
      )}
    </div>
  )
}
