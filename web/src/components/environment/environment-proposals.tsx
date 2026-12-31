import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, useEffect, useId, useRef, useState } from 'react'
import {
  decideEnvironmentProposal,
  EnvironmentRequestError,
  environmentProposalPageSize,
  fetchEnvironmentProposal,
  fetchEnvironmentProposals,
  fetchEnvironments,
} from '../../lib/api'
import { errorMessage, errorSentence } from '../../lib/errors'
import { safePreviewURL } from '../../lib/preview-url'
import { environmentProposalsQueryKey, environmentsQueryKey } from '../../lib/query-keys'
import type { EnvironmentProposal, EnvironmentRow, WorkspaceMembership } from '../../lib/types'
import { absoluteTime, actorName, relativeTime } from '../../lib/utils'
import { workspaceMembersQueryOptions } from '../app-shell'
import { Untrusted } from '../reports/report-card'
import { withQuerySignal } from '../task/use-task-detail'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Textarea } from '../ui/input'
import { IssuedKeyValue } from './environment-key-dialog'
import { refreshEnvironmentReads } from './refresh'

// What each kind asks for, and what an approval does. A kind that is not here
// shows no control, because the page cannot say what its approval does.
const kinds: Record<string, { title: string; effect: string }> = {
  create_environment: { title: 'Create an environment', effect: 'Approval creates this environment.' },
  update_environment: {
    title: 'Edit an environment',
    effect: 'Approval changes only the fields in this list.',
  },
  issue_key: {
    title: 'Issue a key',
    effect: 'Approval issues a key. You see its value once, in this window.',
  },
  revoke_key: { title: 'Revoke a key', effect: 'Approval stops this key at its next use. You cannot undo this.' },
  deploy_pipeline: {
    title: 'Consent to a deploy pipeline',
    effect: 'Approval records your consent only. Conveyor starts no deploy and changes no setting.',
  },
  watcher_binding: {
    title: 'Consent to a watcher',
    effect: 'Approval records your consent only. Conveyor installs no watcher and issues no key.',
  },
}

function kindOf(kind: string) {
  return Object.hasOwn(kinds, kind) ? kinds[kind] : undefined
}

type Field = { name: string; label: string; value: ReactNode }

const muted = (text: string) => <span className="text-muted">{text}</span>

// A pattern in which each character counts. Quotes show where it starts and ends,
// repeated spaces keep their width, and a character that looks like a space, or
// like nothing, shows as its code point.
function ExactText({ children }: { children: string }) {
  const visible = children
    .replace(/["\\]/g, '\\$&')
    .replace(/[^\S ]|[\p{Cc}\p{Cf}]/gu, (character) => `\\u{${character.codePointAt(0)?.toString(16)}}`)
  return (
    <bdi
      data-exact-text
      className="whitespace-pre-wrap font-mono text-xs [overflow-wrap:anywhere]"
    >{`"${visible}"`}</bdi>
  )
}

// The proposed fields in words. `complete` is false when the proposal holds a
// value that the page cannot show, and nobody can approve what they cannot read.
function proposalFields(proposal: EnvironmentProposal, target: EnvironmentRow | undefined) {
  const fields: Field[] = []
  let complete = true
  const editing = proposal.kind === 'update_environment'
  const empty = (clears: string) => muted(editing ? clears : 'None')
  const text = (value: unknown) => {
    if (typeof value === 'string' && value !== '') return <Untrusted className="whitespace-pre-wrap">{value}</Untrusted>
    complete = false
    return muted('This page cannot show this value.')
  }
  const lines = (values: ReactNode[]) => (
    <ul className="space-y-0.5">
      {values.map((value, index) => (
        <li key={index}>{value}</li>
      ))}
    </ul>
  )
  for (const [name, value] of Object.entries(proposal.payload ?? {})) {
    switch (name) {
      case 'name':
        fields.push({ name, label: 'Name', value: text(value) })
        break
      case 'tracked_branches': {
        const branches = Object.entries((value ?? {}) as Record<string, string>)
        fields.push({
          name,
          label: 'Tracked branches',
          value:
            branches.length === 0
              ? empty('Clear all tracked branches')
              : lines(branches.map(([repository, branch]) => text(`${repository}: ${branch}`))),
        })
        break
      }
      case 'github_environments': {
        const names = (value ?? []) as string[]
        fields.push({
          name,
          label: 'GitHub environments',
          value: names.length === 0 ? empty('Clear all GitHub environment names') : lines(names.map(text)),
        })
        break
      }
      case 'version_rule': {
        const rule = value as { kind?: string; text?: string } | null
        fields.push({
          name,
          label: 'Version rule',
          value:
            rule === null ? (
              empty('Clear the version rule')
            ) : rule.kind === 'tag_template' || rule.kind === 'commit_pattern' ? (
              <>
                {rule.kind === 'tag_template' ? 'Tag template' : 'Commit pattern'}:{' '}
                {rule.text ? <ExactText>{rule.text}</ExactText> : text(undefined)}
              </>
            ) : (
              text(undefined)
            ),
        })
        break
      }
      case 'timing_window_minutes':
        fields.push({
          name,
          label: 'Timing window',
          value: typeof value === 'number' ? `${value} ${value === 1 ? 'minute' : 'minutes'}` : text(undefined),
        })
        break
      case 'archived':
        fields.push({
          name,
          label: 'Archived',
          value: value === true ? 'Yes. The keys of the environment stop.' : editing ? 'No. Restore it.' : 'No',
        })
        break
      case 'preview_url':
        fields.push({
          name,
          label: 'Preview link',
          // The address shows as text only. A person opens it after approval.
          value: value === '' ? empty('Clear the preview link') : text(safePreviewURL(value)),
        })
        break
      case 'label':
        fields.push({ name, label: 'Key label', value: text(value) })
        break
      case 'key_id': {
        const key = target?.keys?.find((candidate) => candidate.id === value)
        fields.push({
          name,
          label: 'Key',
          value: (
            <>
              {key && (
                <>
                  <Untrusted>{key.label}</Untrusted>{' '}
                </>
              )}
              <span className="font-mono text-xs">{text(value)}</span>
            </>
          ),
        })
        break
      }
      case 'repository':
        fields.push({ name, label: 'Repository', value: text(value) })
        break
      case 'pipeline':
        fields.push({ name, label: 'Pipeline', value: text(value) })
        break
      case 'service':
        fields.push({ name, label: 'Service', value: text(value) })
        break
      case 'config_references':
        fields.push({
          name,
          label: 'Names of settings',
          value: lines(((value ?? []) as string[]).map(text)),
        })
        break
      default:
        complete = false
        fields.push({ name, label: 'Other field', value: muted('This page cannot show this field.') })
    }
  }
  return { fields, complete: complete && fields.length > 0 }
}

function ProposalFacts({
  proposal,
  fields,
  target,
  members,
}: {
  proposal: EnvironmentProposal
  fields: Field[]
  target: EnvironmentRow | undefined
  members: WorkspaceMembership[] | undefined
}) {
  return (
    <dl className="grid grid-cols-1 gap-x-4 gap-y-1 text-sm sm:grid-cols-[10rem_minmax(0,1fr)]">
      {proposal.environment_id && (
        <>
          <dt className="text-muted">Environment</dt>
          {/* The ID is what an approval acts on, so it always shows. A name can
              change. */}
          <dd data-proposal-target className="min-w-0">
            {target && (
              <>
                <Untrusted className="whitespace-pre-wrap">{target.name}</Untrusted>{' '}
              </>
            )}
            <span className="font-mono text-xs">
              <Untrusted>{proposal.environment_id}</Untrusted>
            </span>
          </dd>
        </>
      )}
      {fields.map((field) => (
        <div key={field.name} data-proposal-field={field.name} className="contents">
          <dt className="text-muted">{field.label}</dt>
          <dd className="min-w-0">{field.value}</dd>
        </div>
      ))}
      <dt className="text-muted">Proposed by</dt>
      <dd className="min-w-0">
        <Untrusted>{actorName(proposal.proposed_by, members)}</Untrusted>,{' '}
        <time dateTime={proposal.created_at} title={absoluteTime(proposal.created_at)}>
          {relativeTime(proposal.created_at)}
        </time>
      </dd>
    </dl>
  )
}

/**
 * The environment changes that wait for a workspace manager. Every member who
 * can view the workspace reads them, and only a manager gets the control. The
 * server checks the right again, and it refuses a work-order session. A failed
 * read stays inside this section, so the environments below keep working.
 */
export function EnvironmentProposals({
  workspace,
  canManage,
  environments,
}: {
  workspace: string
  canManage: boolean
  environments: EnvironmentRow[]
}) {
  const queryClient = useQueryClient()
  const [offset, setOffset] = useState(0)
  // The proposal as the person opened it. A refresh of the list never changes
  // the content or the digest that the open window sends.
  const [reviewed, setReviewed] = useState<EnvironmentProposal | null>(null)
  const page = useQuery({
    queryKey: [...environmentProposalsQueryKey(workspace), offset],
    queryFn: (context) => withQuerySignal(context, (signal) => fetchEnvironmentProposals(workspace, offset, signal)),
    enabled: Boolean(workspace),
    retry: false,
    placeholderData: (previous) => previous,
  })
  const items = page.data?.items ?? []
  const total = page.data?.total ?? 0
  const members = useQuery({
    ...workspaceMembersQueryOptions(workspace),
    enabled: Boolean(workspace) && items.length > 0,
  })
  // Decisions can empty the last page. The list then steps back to the page
  // that is the last one now.
  const settled = page.isSuccess && !page.isPlaceholderData
  useEffect(() => {
    if (settled && offset > 0 && offset >= total)
      setOffset(Math.max(0, Math.ceil(total / environmentProposalPageSize) - 1) * environmentProposalPageSize)
  }, [settled, offset, total])
  // A new proposal can name an environment that changed after the rows below were
  // read, so the rows are read again beside it.
  const shownIds = page.data && items.map((proposal) => proposal.id).join(' ')
  const readIds = useRef(shownIds)
  useEffect(() => {
    const before = readIds.current
    readIds.current = shownIds
    if (before === undefined || before === shownIds) return
    void queryClient.invalidateQueries({ queryKey: environmentsQueryKey(workspace, false) })
    void queryClient.invalidateQueries({ queryKey: environmentsQueryKey(workspace, true) })
  }, [queryClient, shownIds, workspace])
  const targetOf = (proposal: EnvironmentProposal) =>
    environments.find((environment) => environment.id === proposal.environment_id)

  return (
    <>
      {page.isError && (
        <div role="alert" className="flex flex-wrap items-center gap-3 rounded-md bg-failure-soft px-3 py-2 text-sm">
          <span className="text-failure">Conveyor could not read the proposed changes. {errorMessage(page.error)}</span>
          <Button size="sm" variant="outline" onClick={() => void page.refetch()}>
            Try again
          </Button>
        </div>
      )}
      {items.length > 0 && (
        <section
          aria-label="Proposed changes"
          data-environment-proposals
          className="rounded-lg border border-border bg-card"
        >
          <div className="border-b border-border px-4 py-3">
            <h3 className="text-sm font-semibold">
              Proposed changes <span className="tabular-nums text-muted">({total})</span>
            </h3>
            <p className="mt-0.5 text-xs text-muted">
              {canManage
                ? 'Agents or people proposed these changes. Nothing changes until you approve one.'
                : 'Agents or people proposed these changes. Nothing changes until a workspace manager approves one.'}
            </p>
          </div>
          <ul className="divide-y divide-border">
            {items.map((proposal) => {
              const kind = kindOf(proposal.kind)
              const target = targetOf(proposal)
              return (
                <li key={proposal.id} data-environment-proposal={proposal.id} className="space-y-2 px-4 py-3">
                  <div className="flex flex-wrap items-center gap-2">
                    <h4 className="min-w-0 text-sm font-medium">{kind?.title ?? 'A change of an unknown kind'}</h4>
                    <Badge variant="attention">Waiting</Badge>
                    {canManage && kind && (
                      <Button
                        size="sm"
                        variant="outline"
                        className="ml-auto"
                        aria-label={`Review: ${kind.title}${target ? `, ${target.name}` : ''}`}
                        onClick={() => setReviewed(proposal)}
                      >
                        Review
                      </Button>
                    )}
                  </div>
                  {kind ? (
                    <ProposalFacts
                      proposal={proposal}
                      fields={proposalFields(proposal, target).fields}
                      target={target}
                      members={members.data}
                    />
                  ) : (
                    <p className="text-sm text-muted">
                      This page does not know this kind of change, so it offers no decision. Reload the page to get the
                      newest version.
                    </p>
                  )}
                </li>
              )
            })}
          </ul>
          {total > environmentProposalPageSize && (
            <nav
              aria-label="Pages of proposed changes"
              className="flex flex-wrap items-center gap-2 border-t border-border px-4 py-2.5 text-xs text-muted"
            >
              <span className="tabular-nums">
                {offset + 1} to {Math.min(offset + items.length, total)} of {total}
              </span>
              <span className="ml-auto flex gap-1">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={offset === 0 || page.isPlaceholderData}
                  onClick={() => setOffset(Math.max(0, offset - environmentProposalPageSize))}
                >
                  Newer
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={offset + environmentProposalPageSize >= total || page.isPlaceholderData}
                  onClick={() => setOffset(offset + environmentProposalPageSize)}
                >
                  Older
                </Button>
              </span>
            </nav>
          )}
        </section>
      )}
      {canManage && reviewed && (
        <ProposalDialog
          key={reviewed.id}
          workspace={workspace}
          proposal={reviewed}
          members={members.data}
          onClose={() => setReviewed(null)}
        />
      )}
    </>
  )
}

// What the window offers after an answer: both decisions, only the dismissal
// that a stale proposal needs, or nothing more.
type Offer = 'both' | 'dismiss' | 'none'
type Notice = { text: string; offer: Offer }

const lostKeyText =
  'Conveyor approved this change, but no key value arrived here. Conveyor cannot show the value again. Revoke the new key first, and then issue another one.'

function refusalNotice(error: EnvironmentRequestError): Notice {
  switch (error.code) {
    case 'environment_proposal_stale':
      return {
        text: 'The environment changed after this proposal, so Conveyor applied nothing. Dismiss this proposal, and ask for a new one.',
        offer: 'dismiss',
      }
    case 'environment_proposal_changed':
      return {
        text: 'The content of this proposal is not the content that you read. Nothing changed. Close this window, and review the proposal again.',
        offer: 'none',
      }
    case 'environment_proposal_decided':
      return { text: 'Another person already decided this proposal. Your decision changed nothing.', offer: 'none' }
    case 'environment_proposal_not_found':
      return { text: 'This proposal is not in the workspace. Nothing changed.', offer: 'none' }
    case 'person_required':
      return { text: `${errorSentence(error)} Nothing changed.`, offer: 'none' }
  }
  return { text: `${errorSentence(error)} Nothing changed.`, offer: 'both' }
}

// The target of a proposal as the server holds it now. An archived environment
// can be a target too.
async function readTarget(workspace: string, environmentId: string, signal: AbortSignal) {
  for (const archived of [false, true]) {
    const rows = await fetchEnvironments(workspace, archived, signal)
    const found = rows.find((environment) => environment.id === environmentId)
    if (found) return found
  }
  return null
}

/**
 * Shows one proposal in full and records one decision on it. The request names
 * the digest that this window shows. A refused or lost answer is never sent
 * again by the page: it reads the proposal again and says what it found.
 *
 * The window reads the target environment again when it opens. Until that read
 * answers it shows only the ID and holds the approval back, because a name from
 * an older read can belong to another environment now.
 *
 * The value of an approved key lives only in this window's state. The mutation
 * resolves with no value, so no cache holds it, and it is gone when the window
 * closes or the workspace changes.
 */
function ProposalDialog({
  workspace,
  proposal,
  members,
  onClose,
}: {
  workspace: string
  proposal: EnvironmentProposal
  members: WorkspaceMembership[] | undefined
  onClose: () => void
}) {
  const queryClient = useQueryClient()
  const reasonId = useId()
  const [reason, setReason] = useState('')
  const [notice, setNotice] = useState<Notice | null>(null)
  const [keyValue, setKeyValue] = useState('')
  const mounted = useRef(true)
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])
  const kind = kindOf(proposal.kind)
  const targetId = proposal.environment_id
  const targetRead = useQuery({
    queryKey: ['environments', workspace, 'proposal-target', proposal.id],
    queryFn: (context) => withQuerySignal(context, (signal) => readTarget(workspace, targetId as string, signal)),
    enabled: Boolean(targetId),
    retry: false,
    // Each window starts with its own read and never with a kept answer.
    staleTime: 0,
    gcTime: 0,
  })
  const currentRead = targetRead.isSuccess && !targetRead.isFetching
  const target = currentRead ? (targetRead.data ?? undefined) : undefined
  const targetKnown = !targetId || target !== undefined
  const { fields, complete } = proposalFields(proposal, target)
  const show = (next: Notice) => {
    if (mounted.current) setNotice(next)
  }
  const decide = useMutation({
    // An offline browser fails at once. A paused decision would be sent later
    // without the person.
    networkMode: 'always',
    mutationFn: async (decision: 'approve' | 'reject'): Promise<void> => {
      setNotice(null)
      try {
        const outcome = await decideEnvironmentProposal(workspace, proposal, decision, reason.trim())
        if (decision === 'approve' && proposal.kind === 'issue_key') {
          if (!outcome.key?.value) show({ text: lostKeyText, offer: 'none' })
          else if (mounted.current) setKeyValue(outcome.key.value)
        } else if (mounted.current) onClose()
      } catch (error) {
        if (error instanceof EnvironmentRequestError && error.status < 500) {
          show(refusalNotice(error))
          return
        }
        show(await readAgain())
      } finally {
        refreshEnvironmentReads(queryClient, workspace)
      }
    },
  })
  const readAgain = async (): Promise<Notice> => {
    try {
      const current = await fetchEnvironmentProposal(workspace, proposal.id)
      if (current.state === 'pending')
        return {
          text: 'No answer arrived, and the proposal still waits. Read it again before you decide.',
          offer: current.digest === proposal.digest ? 'both' : 'none',
        }
      if (current.state === 'approved')
        return {
          text: proposal.kind === 'issue_key' ? lostKeyText : 'Conveyor has recorded an approval of this proposal.',
          offer: 'none',
        }
      return { text: 'Conveyor has recorded that this proposal was dismissed.', offer: 'none' }
    } catch {
      return {
        text: 'No answer arrived, and Conveyor does not know if it recorded your decision. Close this window, and check the list and the environment before you decide again.',
        offer: 'none',
      }
    }
  }
  const pending = decide.isPending
  const offer = notice?.offer ?? 'both'
  const close = () => {
    if (pending) return
    setKeyValue('')
    onClose()
  }
  return (
    <Dialog label="Review a proposed change" onClose={close}>
      <div className="space-y-4 p-5">
        <h2 className="text-base font-semibold">{kind?.title}</h2>
        {keyValue ? (
          <IssuedKeyValue value={keyValue} name={proposal.payload.label || target?.name || 'the watcher'} />
        ) : (
          <>
            <ProposalFacts proposal={proposal} fields={fields} target={target} members={members} />
            {targetId && targetRead.isFetching && (
              <p role="status" className="text-sm text-muted">
                Conveyor reads the environment as it is now…
              </p>
            )}
            {targetId && !targetRead.isFetching && !targetKnown && (
              <div role="alert" data-proposal-target-unknown className="flex flex-wrap items-center gap-3 text-sm">
                <span className="text-failure">
                  {targetRead.isError
                    ? 'Conveyor could not read this environment, so you cannot approve the change now.'
                    : 'This environment is not in the workspace, so you cannot approve the change.'}
                </span>
                <Button type="button" size="sm" variant="outline" onClick={() => void targetRead.refetch()}>
                  Try again
                </Button>
              </div>
            )}
            <p className="rounded-md bg-raised px-3 py-2 text-sm">{kind?.effect}</p>
            {!complete && (
              <p role="status" className="text-sm text-attention">
                This page cannot show all of this proposal, so you can only dismiss it here.
              </p>
            )}
            {offer !== 'none' && (
              <div>
                <label htmlFor={reasonId} className="mb-1 block text-xs font-medium text-muted">
                  Reason (optional)
                </label>
                <Textarea
                  id={reasonId}
                  value={reason}
                  onChange={(event) => setReason(event.target.value)}
                  maxLength={1000}
                  rows={2}
                  disabled={pending}
                />
              </div>
            )}
          </>
        )}
        {notice && (
          <p role="alert" data-proposal-notice className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
            {notice.text}
          </p>
        )}
        <div className="flex flex-wrap justify-end gap-2">
          {keyValue ? (
            <Button type="button" onClick={close}>
              Done
            </Button>
          ) : (
            <>
              <Button type="button" variant="outline" disabled={pending} onClick={close}>
                {offer === 'none' ? 'Close' : 'Cancel'}
              </Button>
              {offer !== 'none' && (
                <Button type="button" variant="destructive" disabled={pending} onClick={() => decide.mutate('reject')}>
                  {pending && decide.variables === 'reject' ? 'Dismissing…' : 'Dismiss'}
                </Button>
              )}
              {offer === 'both' && complete && (
                <Button type="button" disabled={pending || !targetKnown} onClick={() => decide.mutate('approve')}>
                  {pending && decide.variables === 'approve' ? 'Approving…' : 'Approve'}
                </Button>
              )}
            </>
          )}
        </div>
      </div>
    </Dialog>
  )
}
