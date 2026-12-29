import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Check, X } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import {
  dismissRequirementVersion,
  dismissSystemDesignVersion,
  fetchRequirement,
  fetchSystemDesign,
  resolveDecision,
} from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { MutationWorkspace } from '../../lib/query-keys'
import type { InboxItem, PendingProposal, RequirementView, SystemDesignView } from '../../lib/types'
import { relativeTime } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { decisionHeadline } from '../decisions/decision-model'
import { ConfirmAlert, confirmTriggerKey, useVersionConfirm } from '../documents/version-confirm-dialog'
import { VersionDismissDialog } from '../documents/version-dismiss-dialog'
import { type ReviseTarget, VersionReviseDialog } from '../documents/version-revise-dialog'
import { Button } from '../ui/button'
import { InlineMarkdown } from '../ui/markdown-prose'
import { DecisionFooter } from './decision-footer'
import { Kbd } from './inbox-keyboard'
import { KindPill } from './inbox-kind'
import { ProposalContext } from './proposal-context'
import { nextActionsQueryKey } from './use-next-actions'

export const tierLabels: Record<PendingProposal['tier'], string> = {
  requirement: 'Requirement',
  system_design: 'System Design',
  decision: 'Decision',
}

export function knownTier(tier: string): tier is PendingProposal['tier'] {
  return tier === 'requirement' || tier === 'system_design' || tier === 'decision'
}

// The title a proposal's heading and list row show. A decision has no title of
// its own: the server sends its whole statement, so only its summary shows.
export function proposalHeadline({ tier, title }: Pick<PendingProposal, 'tier' | 'title'>) {
  return tier === 'decision' ? decisionHeadline(title) : title
}

// One opening of the version dismissal dialog. The read behind it answers
// whether the dismissal archives the document, which the person must know
// before they send it.
type DismissalCheck =
  | { state: 'closed' }
  | { state: 'reading' }
  | { state: 'ready'; archivesDocument: boolean }
  | { state: 'failed'; message: string }

interface DismissalOpening {
  workspace: string
  tier: 'requirement' | 'system_design'
  id: string
  version: number
}

function readDocument(
  { tier, id }: Pick<PendingProposal, 'tier' | 'id'>,
  workspace: string,
  signal?: AbortSignal,
): Promise<RequirementView | SystemDesignView> {
  return tier === 'requirement' ? fetchRequirement(id, workspace, signal) : fetchSystemDesign(id, workspace, signal)
}

// The document pages use the same test: with nothing confirmed, dismissing the
// only pending version leaves the document with no version to show.
async function dismissalArchivesDocument({ workspace, tier, id }: DismissalOpening) {
  const view = await readDocument({ tier, id }, workspace)
  return !view.current_version && view.pending_versions.length === 1
}

// The versions a confirm depends on, both taken from one read. An answer
// without them fails the read instead of confirming on a guess.
function confirmVersions(view: RequirementView | SystemDesignView, version?: number | null) {
  const document = 'requirement' in view ? view.requirement : view.document
  if (!document || !Array.isArray(view.pending_versions)) throw new Error('Could not load this document.')
  const target = view.pending_versions.find((pending) => pending.version === version)
  return {
    expected: document.current_version ?? 0,
    pending: view.pending_versions,
    edits: target?.content !== view.current_version?.content,
  }
}

// The selected pending document proposal in the Inbox's detail view
// (component-next-action invariant 36; req-operator-next-action AC-1.8,
// AC-2.6, AC-2.8, AC-2.9). It reads like a task decision: the server's label,
// the proposed change in place, and a footer band of choices with their keys.
// It shows no question, if-ignored sentence, or identifier list (AC-1.9;
// component-next-action invariant 41).
// `onActed` runs after a confirm or dismiss succeeds and when the Revise
// dialog closes; the page moves the selection only if the item then leaves
// (AC-2.10). The acts keep the retired pending-proposals queue's
// rules: Confirm reads the document first, confirms against the current
// version of that read, and asks before it dismisses earlier versions;
// Requirement and System Design Dismiss ask why, Decision Dismiss sends at once; without confirm_documents, or for a tier this client does not
// know, the card is read-only. `sentence` is the server's multi-version note.
export function ProposalDetail({
  item,
  proposal,
  onActed,
}: {
  item: InboxItem
  proposal: PendingProposal
  onActed: () => void
}) {
  const canConfirmDocuments = useWorkspaceCapability('confirm_documents')
  const canProposeDocuments = useWorkspaceCapability('propose_documents')
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const [dismissal, setDismissal] = useState<DismissalCheck>({ state: 'closed' })
  // The opening on screen. A read that finds another opening here, or none, is
  // late and changes nothing.
  const liveOpening = useRef<DismissalOpening | null>(null)
  useEffect(
    () => () => {
      liveOpening.current = null
    },
    [],
  )
  const closeDismissal = () => {
    liveOpening.current = null
    setDismissal({ state: 'closed' })
  }
  // Each opening reads the document itself instead of reusing the preview's
  // cached answer, so the warning is as fresh as the dialog.
  const openDismissal = async (tier: DismissalOpening['tier'], version: number) => {
    const opening: DismissalOpening = { workspace, tier, id: proposal.id, version }
    liveOpening.current = opening
    setDismissal({ state: 'reading' })
    let answer: DismissalCheck
    try {
      answer = { state: 'ready', archivesDocument: await dismissalArchivesDocument(opening) }
    } catch (error) {
      const reason = errorMessage(error, 'Could not load this document.')
      // Some server errors have no full stop, and the next step follows them.
      const sentence = /[.!?]$/.test(reason) ? reason : `${reason}.`
      answer = { state: 'failed', message: `${sentence} Cancel and open Dismiss again.` }
    }
    if (liveOpening.current === opening) setDismissal(answer)
  }
  const dismissing = dismissal.state !== 'closed'
  const [reviseTarget, setReviseTarget] = useState<ReviseTarget | null>(null)
  const refreshList = (acted: string) => client.invalidateQueries({ queryKey: nextActionsQueryKey(acted) })
  const refreshProposals = (acted: string, list = true) =>
    Promise.all([
      list && refreshList(acted),
      client.invalidateQueries({ queryKey: ['pending-proposals', acted] }),
      client.invalidateQueries({ queryKey: ['activity', acted] }),
      client.invalidateQueries({ queryKey: ['task', acted] }),
      client.invalidateQueries({ queryKey: ['requirements', acted] }),
      client.invalidateQueries({ queryKey: ['system-designs', acted] }),
      client.invalidateQueries({ queryKey: ['decisions', acted] }),
    ])
  const resolve = useMutation({
    onMutate: (): MutationWorkspace => ({ workspace }),
    mutationFn: async ({ action, note }: { action: 'confirm' | 'dismiss'; note?: string }) => {
      if (proposal.tier === 'decision') return resolveDecision(workspace, proposal.id, action)
      if (proposal.version == null || action === 'confirm') throw new Error('The proposal did not include a version.')
      return proposal.tier === 'requirement'
        ? dismissRequirementVersion(workspace, proposal.id, proposal.version, note)
        : dismissSystemDesignVersion(workspace, proposal.id, proposal.version, note)
    },
    onSuccess: (_, variables) => {
      if (variables.action === 'dismiss') closeDismissal()
      onActed()
    },
    onSettled: (_data, _error, _variables, context) => refreshProposals(context?.workspace ?? workspace),
  })
  // Follows the preview's own read and starts none. It shows when a reload
  // changes the versions, and when a read succeeds again after a refusal.
  const previewKey = [proposal.tier === 'requirement' ? 'requirement' : 'system-design', workspace, proposal.id]
  const preview = useQuery<RequirementView | SystemDesignView>({
    queryKey: previewKey,
    queryFn: ({ signal }) => readDocument(proposal, workspace, signal),
    enabled: false,
  })
  const previewed = preview.data
  const place = `inbox:${workspace}:${proposal.tier}:${proposal.id}:${proposal.version ?? 0}`
  const confirm = useVersionConfirm({
    place,
    allowed: canConfirmDocuments,
    shown:
      previewed?.pending_versions && !preview.isError
        ? { ...confirmVersions(previewed), at: preview.dataUpdatedAt }
        : undefined,
    document: preview,
    onConfirmed: onActed,
    // The list can lack this proposal after a refusal, and the dialog would go
    // with the card. The list therefore reads again when the person closes it.
    onRefusalClosed: (target) => void refreshList(target.workspace),
    refresh: (target, { refusalOpen }) =>
      Promise.all([
        refreshProposals(target.workspace, !refusalOpen),
        client.invalidateQueries({
          queryKey: [target.kind === 'requirement' ? 'requirement' : 'system-design', target.workspace, target.id],
          exact: true,
        }),
      ]),
  })
  const startConfirm = () => {
    resolve.reset()
    const { tier, id, title, version } = proposal
    if (tier === 'decision' || version == null) return resolve.mutate({ action: 'confirm' })
    // Each opening reads the document itself, so the dialog never lists
    // versions from the preview's older answer.
    confirm.start({
      workspace,
      kind: tier,
      id,
      title,
      version,
      versions: async () => confirmVersions(await readDocument(proposal, workspace), version),
    })
  }
  const action = resolve.isPending ? resolve.variables?.action : undefined
  const known = knownTier(proposal.tier)
  const canAct = canConfirmDocuments && known
  const canRevise = canAct && canProposeDocuments && proposal.tier !== 'decision' && proposal.version != null
  const age = proposalAge(proposal)
  const headline = proposalHeadline(proposal)
  const label = item.label || (known ? `${tierLabels[proposal.tier]} proposal` : 'Document proposal')

  return (
    <article
      data-inbox-item="document_proposal"
      aria-label={headline}
      className="flex min-h-0 min-w-0 flex-1 flex-col rounded-xl border border-border bg-card md:overflow-hidden"
    >
      {confirm.dialog}
      {reviseTarget && (
        <VersionReviseDialog
          target={reviseTarget}
          onClose={() => {
            setReviseTarget(null)
            onActed()
          }}
        />
      )}
      {dismissing && proposal.tier !== 'decision' && proposal.version != null && (
        <VersionDismissDialog
          documentTitle={proposal.title}
          version={proposal.version}
          archivesDocument={dismissal.state === 'ready' && dismissal.archivesDocument}
          pending={resolve.isPending}
          dismissDisabled={dismissal.state !== 'ready'}
          error={
            dismissal.state === 'failed'
              ? dismissal.message
              : resolve.error
                ? errorMessage(resolve.error, 'Could not dismiss this version.')
                : undefined
          }
          onCancel={closeDismissal}
          onConfirm={(note) => {
            if (dismissal.state === 'ready' && !resolve.isPending) resolve.mutate({ action: 'dismiss', note })
          }}
        />
      )}
      <div className="min-h-0 min-w-0 flex-1 space-y-3 overflow-y-auto px-5 pb-5 pt-5">
        <div className="flex flex-wrap items-center gap-2">
          <KindPill kind="document_proposal" label={label} />
          {proposal.version != null && (
            <span data-proposal-version className="font-mono text-[11px] text-muted">
              v{proposal.version}
            </span>
          )}
          {age && (
            <time data-proposal-age dateTime={age.dateTime} title={age.absolute} className="ml-auto text-xs text-faint">
              {age.relative}
            </time>
          )}
        </div>
        <h2
          data-detail-title
          data-confirm-heading={place}
          tabIndex={-1}
          className="break-words text-lg font-semibold leading-snug outline-none"
        >
          <InlineMarkdown>{headline}</InlineMarkdown>
        </h2>
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
          <span>Origin: {originLink(proposal, workspace)}</span>
          {known && contextLink(proposal, workspace)}
        </div>
        {known && (
          <div className="border-t border-border pt-3">
            <ProposalContext proposal={proposal} />
          </div>
        )}
      </div>
      <DecisionFooter>
        {item.sentence && <p className="min-w-0 break-words text-xs text-muted">{item.sentence}</p>}
        {resolve.error && !dismissing && (
          <p className="text-xs text-failure">{errorMessage(resolve.error, 'Could not resolve this proposal.')}</p>
        )}
        {confirm.notice && (
          <div>
            <p className="text-xs font-medium">{confirm.notice.title}</p>
            {confirm.notice.body}
          </div>
        )}
        {canAct && (confirm.phase === 'reading' || confirm.phase === 'failed') && (
          <div className="flex flex-wrap items-center gap-2">
            {confirm.failure ? (
              <ConfirmAlert className="min-w-0 flex-1 text-xs text-failure">{confirm.failure}</ConfirmAlert>
            ) : (
              <p role="status" className="min-w-0 flex-1 text-xs text-muted">
                Checking versions…
              </p>
            )}
            <Button size="sm" variant="secondary" onClick={confirm.close}>
              Cancel
            </Button>
          </div>
        )}
        {canAct && confirm.phase !== 'reading' && confirm.phase !== 'failed' && (
          <div className="flex flex-wrap items-center gap-2">
            <Button
              size="sm"
              className="max-md:flex-1"
              data-shortcut="c"
              data-confirm-trigger={
                proposal.tier === 'decision'
                  ? undefined
                  : confirmTriggerKey(proposal.tier, proposal.id, proposal.version)
              }
              disabled={resolve.isPending || confirm.busy}
              onClick={startConfirm}
            >
              <Check />
              {action === 'confirm' || confirm.sending ? 'Confirming…' : 'Confirm'}
            </Button>
            <Kbd>c</Kbd>
            {canRevise && (
              <Button
                size="sm"
                variant="secondary"
                className="max-md:flex-1"
                data-shortcut="r"
                disabled={resolve.isPending || confirm.busy}
                onClick={() =>
                  setReviseTarget({
                    id: proposal.id,
                    title: proposal.title,
                    tier: proposal.tier as ReviseTarget['tier'],
                    version: proposal.version as number,
                  })
                }
              >
                Revise
              </Button>
            )}
            {canRevise && <Kbd>r</Kbd>}
            <Button
              size="sm"
              variant="ghost"
              className="max-md:flex-1"
              data-shortcut="d"
              disabled={resolve.isPending || confirm.busy}
              onClick={() => {
                resolve.reset()
                if (proposal.tier === 'decision') resolve.mutate({ action: 'dismiss' })
                else if (proposal.version != null) void openDismissal(proposal.tier, proposal.version)
              }}
            >
              <X />
              {action === 'dismiss' ? 'Dismissing…' : 'Dismiss'}
            </Button>
            <Kbd>d</Kbd>
          </div>
        )}
      </DecisionFooter>
    </article>
  )
}

// The proposal's age: the server's age_seconds when it is a finite
// non-negative number, otherwise the relative time of a valid proposed_at,
// and nothing when neither is usable, so the card never prints NaN.
export function proposalAge(proposal: Pick<PendingProposal, 'proposed_at' | 'age_seconds'>) {
  const at = proposal.proposed_at ? new Date(proposal.proposed_at) : undefined
  const validAt = at && Number.isFinite(at.getTime()) && at.getTime() > 0 ? at : undefined
  const seconds = proposal.age_seconds
  const since =
    typeof seconds === 'number' && Number.isFinite(seconds) && seconds >= 0
      ? new Date(Date.now() - seconds * 1000)
      : validAt
  if (!since) return null
  return {
    relative: relativeTime(since.toISOString()),
    since: since.toISOString(),
    dateTime: (validAt ?? since).toISOString(),
    absolute: validAt?.toLocaleString(),
  }
}

function contextLink(proposal: PendingProposal, workspace: string) {
  const className = 'font-medium text-primary hover:underline'
  if (proposal.tier === 'requirement')
    return (
      <Link
        to="/w/$workspaceId/requirements"
        params={{ workspaceId: workspace }}
        search={{ requirement: proposal.id, tab: 'changes', target: proposal.version }}
        className={className}
      >
        View changes →
      </Link>
    )
  if (proposal.tier === 'system_design')
    return (
      <Link
        to="/w/$workspaceId/system-design"
        params={{ workspaceId: workspace }}
        search={{ document: proposal.id, tab: 'changes', target: proposal.version }}
        className={className}
      >
        View changes →
      </Link>
    )
  return (
    <Link
      to="/w/$workspaceId/decisions/$decisionId"
      params={{ workspaceId: workspace, decisionId: proposal.id }}
      className={className}
    >
      View decision →
    </Link>
  )
}

// The origin in plain words for a list row, without its link.
export function originWord(proposal: Pick<PendingProposal, 'origin_type' | 'origin_id'>) {
  if (proposal.origin_type === 'task' && proposal.origin_id) return 'Task'
  if (proposal.origin_type === 'session' && proposal.origin_id) return 'Planning session'
  if (proposal.origin_type === 'drift') return 'Change signal'
  return 'Operator'
}

// The origin in plain words, linked where the factory has a page for it. Its
// identifier stays in the CLI and MCP reads (AC-1.9).
function originLink(proposal: PendingProposal, workspace: string) {
  if (proposal.origin_type === 'task' && proposal.origin_id)
    return (
      <Link
        to="/w/$workspaceId/tasks/$taskId/full"
        params={{ workspaceId: workspace, taskId: proposal.origin_id }}
        className="text-primary hover:underline"
      >
        Task
      </Link>
    )
  if (proposal.origin_type === 'session' && proposal.origin_id)
    return (
      <Link
        to="/w/$workspaceId/planning"
        params={{ workspaceId: workspace }}
        search={{ session: proposal.origin_id }}
        className="text-primary hover:underline"
      >
        Planning session
      </Link>
    )
  if (proposal.origin_type === 'drift') return <>Change signal</>
  return <>Operator</>
}
