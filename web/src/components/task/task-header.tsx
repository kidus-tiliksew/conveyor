import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import {
  Check,
  ChevronDown,
  ChevronUp,
  CircleDot,
  ExternalLink,
  GitBranch,
  GitPullRequest,
  Link2,
  Link2Off,
  Package,
  RotateCcw,
  Terminal,
  Trash2,
  UserRound,
} from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import {
  companionLabel,
  dependencyRelationLabel,
  failedTriage,
  isCompanionAssignee,
  pullRequestURL,
  restartPullRequestOutcome,
  taskCreator,
  taskRestartLinks,
} from '../../lib/activity'
import {
  type AssigneeChoice,
  addTaskDependency,
  cancelTask,
  fetchOpenTasks,
  removeTaskDependency,
  setTaskAssignee,
} from '../../lib/api'
import { findBlueprint } from '../../lib/blueprint'
import { taskStateLabels } from '../../lib/contracts'
import { errorMessage } from '../../lib/errors'
import { relatedTaskRoute } from '../../lib/task-route'
import type { ActivityItem } from '../../lib/types'
import { absoluteTime, cn } from '../../lib/utils'
import { useBlueprints, useWorkspaceCapability, useWorkspaceMembers, useWorkspaceSelection } from '../app-shell'
import { TaskLiveStatus } from '../feedback/live-status'
import { TaskSubscriptionButton } from '../notifications/task-subscription-button'
import { TaskReports } from '../reports/report-list'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { CopyButton } from '../ui/copy-button'
import { Dialog } from '../ui/dialog'
import { Disclosure } from '../ui/disclosure'
import { DropdownMenu, DropdownMenuItem } from '../ui/dropdown-menu'
import { Input, Textarea } from '../ui/input'
import { MarkdownProse, withoutLeadingTitle } from '../ui/markdown-prose'
import { AssigneeChip } from './assignee-chip'
import { TaskPolicyButton } from './frozen-policy-card'
import { RiskTierValue } from './risk-tier'
import { SectionHeading } from './section-heading'
import { StaleContextBadge, StaleContextNotice } from './stale-context-notice'
import { TaskRestartControl, TaskRestartNotice } from './task-restart-dialog'
import { useAssignableCompanions } from './use-assignable-companions'
import { useCollapsibleContent } from './use-collapsible-content'

// The task-header facts: state badges,
// the facts a reviewer actually references — where the work lives, where it
// came from, where to read it — and the task-run command
// (component-web-task-surfaces). Anything the specification card or the timeline already states is
// deliberately absent: the header introduces the task, it does not summarize
// the whole page.
//
// The header's sections, each usable on its own: the sheet stacks them, and the
// full route places them in its reading column and inspector
// (component-web-task-surfaces invariant 32).
function useTaskHeaderState(item: ActivityItem, variant: 'sheet' | 'full') {
  const members = useWorkspaceMembers()
  const creator = taskCreator(item.summaries?.creator, members.data)
  const restartLinks = taskRestartLinks(item.task)
  const closeOutcome = restartPullRequestOutcome(item.task)
  const canOperate = useWorkspaceCapability('operate_gates')
  const prURL = pullRequestURL(item.summaries)
  const relatedRoute = relatedTaskRoute(variant)
  // The parent is a blueprint anchor, which no longer rides the activity feed;
  // the blueprint projection is where its title now lives.
  const { data: blueprints } = useBlueprints()
  const parent = findBlueprint(blueprints, item.task.parent_task_id ?? '')?.task
  const blockingIDs = new Set(item.task.blocking_task_ids ?? [])
  const unsatisfiableIDs = new Set(item.stalled?.unsatisfiable_edge ? (item.stalled.blocking_task_ids ?? []) : [])
  const triageFailure = failedTriage(item)
  // The Board's language: an open next action names the state, so one state
  // keeps one name across the header chip, the card and the gate. A stalled task
  // whose action is still an agent's says Stalled, since that is the news.
  const action = item.next_action?.kind === 'terminal' ? undefined : item.next_action
  const stateLabel = triageFailure
    ? 'Triage failed'
    : action?.actor === 'operator'
      ? action.label
      : item.stalled?.needed
        ? 'Stalled'
        : (action?.label ?? taskStateLabels[item.task.state] ?? item.task.state)
  const mergedChildren = item.task.children?.filter((child) => child.state === 'merged').length ?? 0
  const closedChildren = item.task.children?.filter((child) => child.state === 'closed').length ?? 0
  const openChildren = (item.task.children?.length ?? 0) - mergedChildren - closedChildren
  const childRollup = [
    mergedChildren > 0 ? `${mergedChildren} merged` : '',
    closedChildren > 0 ? `${closedChildren} closed` : '',
    openChildren > 0 ? `${openChildren} open` : '',
  ]
    .filter(Boolean)
    .join(' · ')

  return {
    creator,
    restartLinks,
    closeOutcome,
    canOperate,
    prURL,
    relatedRoute,
    parent,
    blockingIDs,
    unsatisfiableIDs,
    triageFailure,
    action,
    stateLabel,
    childRollup,
  }
}

// Status row, notices, title, and description.
export function TaskIdentity({
  item,
  variant,
  headingRef,
}: {
  item: ActivityItem
  variant: 'sheet' | 'full'
  headingRef?: (heading: HTMLHeadingElement | null) => void
}) {
  const { workspace } = useWorkspaceSelection()
  const { restartLinks, closeOutcome, canOperate, relatedRoute, unsatisfiableIDs, triageFailure, action, stateLabel } =
    useTaskHeaderState(item, variant)
  const Heading = variant === 'full' ? 'h1' : 'h2'
  return (
    <div>
      {/* A fixed minimum height, so the title stays put between tasks that have
          the overflow menu and tasks that do not. */}
      <div className="mb-3 flex min-h-8 flex-wrap items-start gap-1.5">
        <div className="flex min-h-8 min-w-0 flex-1 flex-wrap items-center gap-1.5">
          {/* Approved reads as good news even while it waits at the gate —
            amber stays reserved for states that are genuinely stuck. */}
          <Disclosure
            label={`Task status: ${stateLabel}`}
            triggerClassName="rounded-md focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
            content={triageFailure?.reason ?? item.stalled?.reason ?? `Current task status: ${stateLabel}.`}
            contentClassName="pointer-events-none bottom-full top-auto left-0 z-10 mb-1.5 w-56 border-0 bg-foreground px-2.5 py-1.5 text-[11px] leading-4 text-background shadow-md transition-opacity after:absolute after:left-3 after:top-full after:border-4 after:border-transparent after:border-t-foreground"
          >
            <Badge
              variant={
                action?.actor === 'operator'
                  ? 'attention'
                  : item.task.state === 'approved' || item.task.state === 'merged'
                    ? 'positive'
                    : item.needs_attention
                      ? 'attention'
                      : 'outline'
              }
            >
              {stateLabel}
            </Badge>
          </Disclosure>
          {restartLinks.to && (
            <Link
              to={relatedRoute}
              params={{ workspaceId: workspace, taskId: restartLinks.to }}
              className="text-sm text-primary underline"
            >
              Started over as {restartLinks.to}
            </Link>
          )}
          {/* The status badge and the dependency list state a wait on other
              tasks, so no waiting badge repeats it. The task ID shows only in
              the properties (component-web-task-surfaces invariant 76). The
              next action already names this state when it is the open one. */}
          {unsatisfiableIDs.size > 0 && action?.kind !== 'dependency_unsatisfiable' && (
            <Badge variant="attention">Dependency needs attention</Badge>
          )}
          <StaleContextBadge item={item} />
          {item.task.class && <span className="text-xs text-muted">{sentenceCase(item.task.class)}</span>}
        </div>
        {/* The caller's own subscription. Every member who can view the task
            sees it, so it sits outside the gate capability check
            (req-operator-notifications AC-4.3). From sm up it sits beside the
            status group. Below sm it takes its own row under the status row
            and above the title. */}
        <div className="order-last flex min-h-8 basis-full items-center gap-1 sm:order-none sm:basis-auto">
          <TaskSubscriptionButton key={`${workspace}:${item.task.id}`} workspace={workspace} taskId={item.task.id} />
          {/* The frozen policy and review seat floor open from here, and no
              policy card renders (invariant 76; DEC-192). */}
          <TaskPolicyButton key={`policy:${workspace}:${item.task.id}`} item={item} />
        </div>
        {/* Controls sit apart from the status chips, and never wrap under
            them: a destructive action does not belong in the row the eye reads
            for state. */}
        {canOperate && <TaskActions key={item.task.id} item={item} variant={variant} />}
      </div>
      <TaskRestartNotice taskId={item.task.id} />
      <StaleContextNotice item={item} />
      {restartLinks.from && (
        <p className="my-2 text-sm text-muted">
          Restarted from{' '}
          <Link
            to={relatedRoute}
            params={{ workspaceId: workspace, taskId: restartLinks.from }}
            className="text-primary underline"
          >
            {restartLinks.from}
          </Link>
        </p>
      )}
      {closeOutcome && <p className="my-2 text-sm text-muted">{closeOutcome}</p>}
      {item.task.intake_operator_direction?.trim() && (
        <section aria-label="Operator direction" className="my-3 rounded-md border border-border p-3 text-sm">
          <p className="font-medium">Operator direction</p>
          <p className="mt-1 whitespace-pre-wrap">{item.task.intake_operator_direction}</p>
        </section>
      )}
      <Heading ref={headingRef} className="text-xl font-semibold leading-snug tracking-tight text-balance">
        {item.task.title}
      </Heading>
      {item.task.body && <TaskBody body={withoutLeadingTitle(item.task.body, item.task.title)} />}
    </div>
  )
}

// The facts grid, a merged task's live status and open reports, and the
// blueprint children. Dependencies have their own section, TaskDependencies. `columns: 'two'` pairs facts from lg up; the full
// route's inspector keeps one column.
export function TaskFacts({
  item,
  variant,
  columns,
  className,
}: {
  item: ActivityItem
  variant: 'sheet' | 'full'
  columns: 'one' | 'two'
  className?: string
}) {
  const { workspace } = useWorkspaceSelection()
  const { creator, prURL, relatedRoute, parent, childRollup } = useTaskHeaderState(item, variant)
  return (
    <div>
      <dl
        className={cn(
          'mt-5 grid grid-cols-[minmax(5.5rem,max-content)_minmax(0,1fr)] items-center gap-x-4 gap-y-2 border-y border-border py-3.5 text-sm leading-5',
          columns === 'two' &&
            'lg:grid-cols-[minmax(6.5rem,max-content)_minmax(0,1fr)_minmax(6.5rem,max-content)_minmax(0,1fr)] lg:gap-x-10',
          className,
        )}
      >
        {/* The task ID leads, copyable whole; a long ID truncates inside its
            column instead of widening the page. */}
        <Fact
          label="Task ID"
          valueClassName="flex items-center gap-1"
          value={
            <>
              <span className="min-w-0 truncate font-mono text-xs" data-task-id-value>
                {item.task.id}
              </span>
              <CopyButton value={item.task.id} label="Copy task ID" className="-my-1.5 size-7 shrink-0" />
            </>
          }
        />
        <Fact label="Repository" value={item.task.repo} />
        {/* The crate the task belongs to, linked to its page (req-crates
            AC-5.6). */}
        {item.task.crate && (
          <Fact
            label="Crate"
            value={
              <Link
                to="/w/$workspaceId/crates/$crateId"
                params={{ workspaceId: workspace, crateId: item.task.crate.id }}
                data-task-crate={item.task.crate.id}
                className="inline-flex max-w-full items-center gap-1.5 hover:text-primary hover:underline"
              >
                <Package aria-hidden className="size-3 shrink-0 text-faint" />
                <span className="truncate">{item.task.crate.name}</span>
              </Link>
            }
          />
        )}
        <Fact
          label="Branch"
          value={
            <span className="inline-flex max-w-full items-center gap-1.5 font-mono text-xs">
              <GitBranch aria-hidden className="size-3 shrink-0 text-faint" />
              <span className="truncate">{item.task.branch}</span>
              <span className="shrink-0 text-faint">← {item.task.base_branch}</span>
            </span>
          }
        />
        {prURL && (
          <Fact
            label="Pull request"
            value={
              <a
                href={prURL}
                target="_blank"
                rel="noreferrer"
                className="inline-flex max-w-full items-center gap-1.5 hover:text-primary hover:underline"
              >
                <GitPullRequest aria-hidden className="size-3 shrink-0 text-faint" />
                <span className="truncate">{forgeReference(prURL)}</span>
                <ExternalLink aria-hidden className="size-3 shrink-0 text-faint" />
              </a>
            }
          />
        )}
        {item.risk && <Fact label="Risk tier" valueClassName="min-w-0" value={<RiskTierValue risk={item.risk} />} />}
        {item.task.github && (
          <Fact
            label="Issue"
            value={
              item.task.github.issue_url ? (
                <a
                  href={item.task.github.issue_url}
                  target="_blank"
                  rel="noreferrer"
                  className="inline-flex max-w-full items-center gap-1.5 hover:text-primary hover:underline"
                >
                  <CircleDot aria-hidden className="size-3 shrink-0 text-faint" />
                  <span className="truncate">
                    {item.task.github.repository}#{item.task.github.issue_number}
                  </span>
                  <ExternalLink aria-hidden className="size-3 shrink-0 text-faint" />
                </a>
              ) : (
                `${item.task.github.state} · plan v${item.task.github.spec_version}`
              )
            }
          />
        )}
        {/* A labelled fact answers "who holds this?", so it says Unassigned
            rather than going blank — unlike the list rows and board cards,
            where absence is the answer. */}
        {/* A Companion chip wraps so its mark stays visible beside a long name
            (component-web-task-surfaces invariant 36). */}
        <Fact
          label="Assignee"
          valueClassName={isCompanionAssignee(item.task.assignee) ? 'break-words' : undefined}
          value={
            item.task.assignee ? (
              <AssigneeChip assignee={item.task.assignee} />
            ) : (
              <span className="text-muted">Unassigned</span>
            )
          }
        />
        <Fact
          label="Created"
          startRow
          value={
            <span className="inline-flex min-w-0 max-w-full items-baseline gap-1.5">
              <span className="shrink-0">{absoluteTime(item.task.created_at)}</span>
              <span className="min-w-0 truncate text-muted" data-task-creator>
                by <span title={creator.detail}>{creator.label}</span>
                {/* left-0 pins the absolutely positioned text inside the row so a
                    long identity never widens the page. */}
                <span className="sr-only left-0"> ({creator.detail})</span>
              </span>
            </span>
          }
        />
        {item.task.parent_task_id && (
          <Fact
            label="Parent blueprint"
            value={
              // The parent is an intent artifact, not work, so this reference
              // leaves the task routes for the blueprint's canonical home,
              // unlike dependencies above, which are tasks.
              <span className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
                <Link
                  to="/w/$workspaceId/blueprints/$taskId"
                  params={{ workspaceId: workspace, taskId: item.task.parent_task_id }}
                  className="text-primary hover:underline"
                >
                  {parent?.title ?? item.task.parent_task_id}
                  {item.task.origin_spec_version ? ` · plan v${item.task.origin_spec_version}` : ''}
                </Link>
                {/* Blueprint history left the sidebar with the rest of the
                    parked presentation (AC-4.1), so the records reach through
                    the tasks that came from them instead. */}
                <Link
                  to="/w/$workspaceId/blueprints"
                  params={{ workspaceId: workspace }}
                  className="text-faint hover:text-primary hover:underline"
                >
                  Blueprint history
                </Link>
              </span>
            }
          />
        )}
      </dl>

      {/* A merged task's status in each relevant environment, and a task's
          preview links in any state, in the shared facts so the sheet and the
          full page both show them. */}
      <TaskLiveStatus taskId={item.task.id} merged={item.task.state === 'merged'} />
      {/* A merged task's open reports, after its live status. A task with no
          open report shows no new part (component-feedback-reports
          invariant 26). */}
      {item.task.state === 'merged' && <TaskReports taskId={item.task.id} />}

      {(item.task.children?.length ?? 0) > 0 && (
        <section className="mt-5 rounded-md border border-border">
          <div className="flex items-baseline justify-between gap-3 border-b border-border px-3 py-2">
            <SectionHeading count={item.task.children!.length}>Blueprint tasks</SectionHeading>
            <span className="text-[11px] text-faint">{childRollup}</span>
          </div>
          <ul className="space-y-1.5 px-3 py-2.5">
            {item.task.children!.map((child) => (
              <li key={child.id} className="flex items-center gap-2 text-xs">
                <Badge variant="mono">{child.origin_sub_id}</Badge>
                <Link
                  to={relatedRoute}
                  params={{ workspaceId: workspace, taskId: child.id }}
                  className="min-w-0 flex-1 truncate text-primary hover:underline"
                >
                  {child.title}
                </Link>
                <span className="text-faint">{taskStateLabels[child.state] ?? child.state}</span>
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  )
}

// The order the dependency summary names its groups in. A relation outside
// these three, such as a state label, follows them in the order rows show it.
const dependencyGroupOrder = ['Needs attention', 'Waiting', 'Satisfied']

// The tasks this task depends on, in their own section after the properties
// and never as a property (component-web-task-surfaces invariant 77). The
// heading names the count and how many rows are in each relation, omitting
// empty groups. Rows that still block come first, each linking its task and
// stating its relation. With the status badge, this list states a wait on
// other tasks, so that wait has no next-action card (req-operator-next-action
// AC-7.1, AC-6.11; DEC-192).
export function TaskDependencies({ item, variant }: { item: ActivityItem; variant: 'sheet' | 'full' }) {
  const { workspace } = useWorkspaceSelection()
  const { canOperate, relatedRoute, blockingIDs, unsatisfiableIDs } = useTaskHeaderState(item, variant)
  const dependencies = item.task.dependencies ?? []
  if (dependencies.length === 0) return null
  const blocks = (id: string) => blockingIDs.has(id) || unsatisfiableIDs.has(id)
  // A stable partition keeps the server's order inside each group.
  const rows = [
    ...dependencies.filter((dependency) => blocks(dependency.id)),
    ...dependencies.filter((dependency) => !blocks(dependency.id)),
  ].map((dependency) => ({
    dependency,
    relation: dependencyRelationLabel(
      dependency.state,
      blockingIDs.has(dependency.id),
      unsatisfiableIDs.has(dependency.id),
    ),
  }))
  const counts = new Map<string, number>()
  for (const label of dependencyGroupOrder) counts.set(label, 0)
  for (const { relation } of rows) counts.set(relation, (counts.get(relation) ?? 0) + 1)
  const summary = [...counts]
    .filter(([, count]) => count > 0)
    .map(([label, count]) => `${count} ${label.toLowerCase()}`)
    .join(' · ')
  return (
    <section aria-label="Depends on" className="min-w-0 rounded-md border border-border">
      <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5 border-b border-border px-3 py-2">
        <SectionHeading count={dependencies.length}>Depends on</SectionHeading>
        <span className="text-[11px] text-faint" data-dependency-summary>
          {summary}
        </span>
      </div>
      <ul className="space-y-1.5 px-3 py-2.5">
        {rows.map(({ dependency, relation }) => (
          // The title truncates on its own; the relation is a separate chip so
          // it is never clipped with the title.
          <li key={dependency.id} className="flex min-w-0 items-center gap-2 text-sm" data-dependency-row>
            <Link
              to={relatedRoute}
              params={{ workspaceId: workspace, taskId: dependency.id }}
              aria-label={`${dependency.title || dependency.id} · ${relation}`}
              className="min-w-0 flex-1 truncate hover:text-primary hover:underline"
            >
              {dependency.title || dependency.id}
            </Link>
            <Badge
              variant={
                unsatisfiableIDs.has(dependency.id)
                  ? 'attention'
                  : dependency.state === 'merged'
                    ? 'positive'
                    : 'default'
              }
              className="shrink-0"
            >
              {relation}
            </Badge>
          </li>
        ))}
      </ul>
      {canOperate && unsatisfiableIDs.size > 0 && (
        <div className="px-3 pb-3 [&>section]:mt-0">
          <UnlinkDependencyControl item={item} dependencyIDs={[...unsatisfiableIDs]} />
        </div>
      )}
    </section>
  )
}

function TaskActions({ item, variant }: { item: ActivityItem; variant: 'sheet' | 'full' }) {
  const [action, setAction] = useState<'dependency' | 'assign' | 'cancel' | 'restart' | null>(null)
  const canAssign = useWorkspaceCapability('set_assignee')
  const { workspace } = useWorkspaceSelection()
  const close = () => setAction(null)
  if (item.task.state === 'merged' || item.task.state === 'closed') return null
  return (
    <div className="flex shrink-0 items-center gap-0.5">
      {/* The operations live behind the overflow menu so the header stays
          quieter than the title. Each confirms before acting; the
          confirmation returns focus to whichever control opened it. A task
          carries no hold, so there is no hold action (DEC-125(3)). */}
      <DropdownMenu label="Task actions" trigger="overflow">
        <DropdownMenuItem onSelect={() => setAction('dependency')}>
          <Link2 /> Link dependency
        </DropdownMenuItem>
        {canAssign && Boolean(workspace) && (
          <DropdownMenuItem onSelect={() => setAction('assign')}>
            <UserRound /> {item.task.assignee ? 'Reassign' : 'Assign'}
          </DropdownMenuItem>
        )}
        <hr className="my-1 border-border" />
        <DropdownMenuItem destructive onSelect={() => setAction('cancel')}>
          <Trash2 /> Cancel task
        </DropdownMenuItem>
        <DropdownMenuItem destructive onSelect={() => setAction('restart')}>
          <RotateCcw /> Start over
        </DropdownMenuItem>
      </DropdownMenu>
      {action === 'dependency' && <LinkDependencyControl item={item} onClose={close} />}
      {action === 'assign' && <AssigneeControl item={item} onClose={close} />}
      {action === 'cancel' && <CancelControl item={item} onClose={close} />}
      {action === 'restart' && <TaskRestartControl item={item} variant={variant} onClose={close} />}
    </div>
  )
}

function LinkDependencyControl({ item, onClose }: { item: ActivityItem; onClose: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const [search, setSearch] = useState('')
  const [selectedID, setSelectedID] = useState('')
  const [reason, setReason] = useState('')
  const requestID = useRef(crypto.randomUUID())
  const tasks = useQuery({
    queryKey: ['tasks', workspace, 'dependency-candidates'],
    queryFn: () => fetchOpenTasks(workspace),
    enabled: Boolean(workspace),
  })
  const existing = new Set(item.task.dependencies?.map((dependency) => dependency.id) ?? [])
  const query = search.trim().toLowerCase()
  const candidates = (tasks.data ?? []).filter(
    (task) =>
      task.id !== item.task.id &&
      !existing.has(task.id) &&
      task.state !== 'merged' &&
      task.state !== 'closed' &&
      (!query || task.id.toLowerCase().includes(query) || task.title.toLowerCase().includes(query)),
  )
  const selected =
    candidates.find((task) => task.id === selectedID) ?? tasks.data?.find((task) => task.id === selectedID)
  const mutation = useMutation({
    mutationFn: () => addTaskDependency(workspace, item.task.id, selectedID, reason.trim(), requestID.current),
    onSuccess: () => {
      onClose()
      setSearch('')
      setSelectedID('')
      setReason('')
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
      void queryClient.invalidateQueries({ queryKey: ['task', item.task.workspace, item.task.id] })
    },
  })
  const closeDialog = () => {
    mutation.reset()
    onClose()
    setSearch('')
    setSelectedID('')
    setReason('')
  }
  if (item.task.state === 'merged' || item.task.state === 'closed') return null
  return (
    <>
      <Dialog label="Link dependency" onClose={() => !mutation.isPending && closeDialog()}>
        <div className="border-b border-border px-5 py-4">
          <h2 className="font-semibold">What should this task depend on?</h2>
          <p className="mt-1 text-sm leading-6 text-muted">
            Choose an open task. This task will wait for it to merge before future implementation work can start.
          </p>
        </div>
        <div className="space-y-4 px-5 py-4">
          <label htmlFor="link-dependency-search" className="block text-sm font-medium">
            Search open tasks
            <Input
              id="link-dependency-search"
              autoFocus
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder="Task title or ID"
              className="mt-1.5"
            />
          </label>
          <div className="max-h-48 overflow-y-auto rounded-md border border-border">
            {tasks.isPending && <p className="p-3 text-sm text-muted">Loading open tasks…</p>}
            {tasks.error != null && <p className="p-3 text-sm text-failure">Could not load open tasks.</p>}
            {!tasks.isPending && tasks.error == null && candidates.length === 0 && (
              <p className="p-3 text-sm text-muted">No matching open tasks.</p>
            )}
            {candidates.map((task) => (
              <button
                key={task.id}
                type="button"
                aria-pressed={selectedID === task.id}
                onClick={() => setSelectedID(task.id)}
                className={cn(
                  'block w-full border-b border-border px-3 py-2 text-left last:border-0 hover:bg-surface',
                  selectedID === task.id && 'bg-primary-soft',
                )}
              >
                <span className="block text-sm font-medium">{task.title || task.id}</span>
                <span className="block font-mono text-[11px] text-faint">{task.id}</span>
              </button>
            ))}
          </div>
          {selected && <p className="text-xs text-muted">This task will depend on {selected.title || selected.id}.</p>}
          <label htmlFor="link-dependency-reason" className="block text-sm font-medium">
            Reason
            <Textarea
              id="link-dependency-reason"
              value={reason}
              maxLength={200}
              onChange={(event) => setReason(event.target.value)}
              placeholder="Why should this task wait for the selected task?"
              className="mt-1.5"
            />
          </label>
          {mutation.error != null && <p className="text-sm text-failure">{errorMessage(mutation.error)}</p>}
          <div className="flex justify-end gap-2">
            <Button variant="secondary" onClick={closeDialog} disabled={mutation.isPending}>
              Cancel
            </Button>
            <Button onClick={() => mutation.mutate()} disabled={mutation.isPending || !selectedID || !reason.trim()}>
              {mutation.isPending ? 'Linking…' : 'Add dependency'}
            </Button>
          </div>
        </div>
      </Dialog>
    </>
  )
}

function UnlinkDependencyControl({ item, dependencyIDs }: { item: ActivityItem; dependencyIDs: string[] }) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const [selectedID, setSelectedID] = useState('')
  const [reason, setReason] = useState('')
  const requestID = useRef(crypto.randomUUID())
  const selected = item.task.dependencies?.find((dependency) => dependency.id === selectedID)
  const mutation = useMutation({
    mutationFn: () => removeTaskDependency(workspace, item.task.id, selectedID, reason.trim(), requestID.current),
    onSuccess: () => {
      setSelectedID('')
      setReason('')
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
      void queryClient.invalidateQueries({ queryKey: ['task', item.task.workspace, item.task.id] })
    },
  })
  const openDialog = (id: string) => {
    requestID.current = crypto.randomUUID()
    mutation.reset()
    setReason('')
    setSelectedID(id)
  }
  const closeDialog = () => {
    mutation.reset()
    setReason('')
    setSelectedID('')
  }
  return (
    <section className="mt-4 min-w-0 rounded-md border border-attention/40 p-3" aria-label="Dependency needs attention">
      <p className="text-sm font-medium text-attention">A dependency closed without merging</p>
      <p className="mt-1 text-xs leading-5 text-muted">
        Remove the dependency with an audit reason so this task can continue, or cancel the task above.
      </p>
      <ul className="mt-2.5 space-y-2.5">
        {dependencyIDs.map((id) => {
          const title = item.task.dependencies?.find((entry) => entry.id === id)?.title ?? id
          return (
            <li key={id} className="min-w-0">
              <p className="truncate text-xs font-medium text-foreground" title={title}>
                {title}
              </p>
              <Button
                variant="secondary"
                size="sm"
                className="mt-1.5 min-w-0 max-w-full"
                aria-label={`Unlink dependency ${title}`}
                onClick={() => openDialog(id)}
              >
                <Link2Off /> Unlink dependency
              </Button>
            </li>
          )
        })}
      </ul>
      {selectedID && (
        <Dialog label="Unlink dependency" onClose={() => !mutation.isPending && closeDialog()}>
          <div className="border-b border-border px-5 py-4">
            <h2 className="font-semibold">Remove this dependency?</h2>
            <p className="mt-1 text-sm leading-6 text-muted">
              {selected?.title ?? selectedID} closed without merging. Removing it is audited and may let this task
              continue.
            </p>
          </div>
          <div className="space-y-4 px-5 py-4">
            <label htmlFor="unlink-dependency-reason" className="block text-sm font-medium">
              Reason
              <Textarea
                id="unlink-dependency-reason"
                autoFocus
                value={reason}
                maxLength={200}
                onChange={(event) => setReason(event.target.value)}
                placeholder="Why should this dependency be removed?"
                className="mt-1.5"
              />
            </label>
            {mutation.error != null && <p className="text-sm text-failure">{errorMessage(mutation.error)}</p>}
            <div className="flex justify-end gap-2">
              <Button variant="secondary" onClick={closeDialog} disabled={mutation.isPending}>
                Keep dependency
              </Button>
              <Button onClick={() => mutation.mutate()} disabled={mutation.isPending || !reason.trim()}>
                {mutation.isPending ? 'Removing…' : 'Remove dependency'}
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </section>
  )
}

// Cancel is lifecycle, not an execution affordance, so the blueprint detail
// keeps it while suppressing checkout and branch. Its
// consequences for children are whatever the backend does today.
export function CancelControl({ item, onClose }: { item: ActivityItem; onClose?: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const [open, setLocalOpen] = useState(Boolean(onClose))
  const setOpen = (value: boolean) => {
    setLocalOpen(value)
    if (!value) onClose?.()
  }
  const [reason, setReason] = useState('')
  const mutation = useMutation({
    mutationFn: () => cancelTask(workspace, item.task.id, reason.trim()),
    onSuccess: () => {
      setOpen(false)
      setReason('')
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
      void queryClient.invalidateQueries({ queryKey: ['task'] })
    },
  })
  const terminal = item.task.state === 'merged' || item.task.state === 'closed'
  if (terminal) return null
  return (
    <>
      {!onClose && (
        <button
          type="button"
          onClick={() => setOpen(true)}
          className="inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs font-medium leading-4 text-muted transition-colors hover:bg-failure-soft hover:text-failure [&_svg]:size-3.5"
        >
          <Trash2 /> Cancel task
        </button>
      )}
      {open && (
        <Dialog label="Cancel task" onClose={() => !mutation.isPending && setOpen(false)}>
          <div className="border-b border-border px-5 py-4">
            <h2 className="font-semibold">Cancel this task?</h2>
            <p className="mt-1 text-sm leading-6 text-muted">
              This closes the pipeline and cancels active work orders. It does not delete the branch, worktree, issue,
              or pull request.
            </p>
          </div>
          <div className="space-y-4 px-5 py-4">
            <label htmlFor="cancel-task-reason" className="block text-sm font-medium">
              Reason (optional)
              <Textarea
                id="cancel-task-reason"
                autoFocus
                value={reason}
                maxLength={255}
                onChange={(event) => setReason(event.target.value)}
                placeholder="Why are you cancelling this task?"
                className="mt-1.5"
              />
            </label>
            {mutation.error != null && <p className="text-sm text-failure">{errorMessage(mutation.error)}</p>}
            <div className="flex justify-end gap-2">
              <Button variant="secondary" onClick={() => setOpen(false)} disabled={mutation.isPending}>
                Keep task
              </Button>
              <Button variant="danger" onClick={() => mutation.mutate()} disabled={mutation.isPending}>
                {mutation.isPending ? 'Cancelling…' : 'Cancel task'}
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </>
  )
}

function TaskBody({ body }: { body: string }) {
  const [expanded, setExpanded] = useState(false)
  const collapse = useCollapsibleContent(128, expanded)
  const viewportID = useId()

  return (
    <div className="mt-4 max-w-3xl">
      <div className="relative">
        <div ref={collapse.viewportRef} id={viewportID} style={collapse.viewportStyle}>
          <MarkdownProse className="markdown-demoted text-sm">{body}</MarkdownProse>
        </div>
        {collapse.clamped && (
          <div
            aria-hidden="true"
            className={cn('spec-overflow-shadow pointer-events-none absolute inset-x-0 bottom-0', collapse.fadeClass)}
            data-task-body-overflow-shadow
          />
        )}
      </div>
      {collapse.collapsible && (
        <button
          type="button"
          aria-controls={viewportID}
          aria-expanded={expanded}
          onClick={() => setExpanded((value) => !value)}
          className="mt-1 inline-flex items-center gap-1 rounded text-xs font-medium text-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-primary"
        >
          {expanded ? (
            <ChevronUp aria-hidden="true" className="size-3.5" />
          ) : (
            <ChevronDown aria-hidden="true" className="size-3.5" />
          )}
          {expanded ? 'Show less description' : 'Show full description'}
        </button>
      )}
    </div>
  )
}

/**
 * Set, reassign, or clear the task's assignee from the workspace's own member
 * list or its assignable Companion connections (req-task-lifecycle-and-queue
 * AC-2.4, AC-2.5; DEC-173(4)). Assigning constrains who
 * may claim the task's work orders; it never touches queue order
 * (req-task-lifecycle-and-queue AC-2.3, AC-2.7; DEC-125(4)).
 *
 * Assignment is an operator act, carried by the `set_assignee` capability. The
 * caller's role for this workspace comes from the server's own self-identity
 * read rather than being guessed in the browser, so a member simply has no
 * control. Every member still reads the assignee wherever it is rendered — the
 * members list itself is a co-member read, never a user directory (AC-3.2).
 */
function AssigneeControl({ item, onClose }: { item: ActivityItem; onClose: () => void }) {
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const ref = useRef<HTMLDivElement>(null)
  const membersHeading = useId()
  const companionsHeading = useId()
  const terminal = item.task.state === 'merged' || item.task.state === 'closed'
  const enabled = Boolean(workspace) && !terminal
  const canAssign = useWorkspaceCapability('set_assignee')
  const members = useWorkspaceMembers()
  // The connections are a separate read behind set_assignee, so a failure
  // leaves the members usable (component-web-task-surfaces invariant 36).
  const companions = useAssignableCompanions(enabled)
  const mutation = useMutation({
    mutationFn: (choice: AssigneeChoice) => setTaskAssignee(workspace, item.task.id, choice),
    onSuccess: () => {
      onClose()
      void queryClient.invalidateQueries({ queryKey: ['activity'] })
      void queryClient.invalidateQueries({ queryKey: ['task', item.task.workspace, item.task.id] })
    },
  })
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose
  useEffect(() => {
    const previous = document.activeElement
    ref.current?.querySelector<HTMLButtonElement>('button')?.focus()
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.stopImmediatePropagation()
        onCloseRef.current()
      }
    }
    const close = (event: MouseEvent) => {
      if (!ref.current?.contains(event.target as Node)) onCloseRef.current()
    }
    document.addEventListener('mousedown', close)
    document.addEventListener('keydown', onKeyDown, true)
    return () => {
      document.removeEventListener('mousedown', close)
      document.removeEventListener('keydown', onKeyDown, true)
      if (previous instanceof HTMLElement) previous.focus()
    }
  }, [])
  if (!enabled || !canAssign) return null
  const roster = members.data ?? []
  const assignee = item.task.assignee
  const optionClass =
    'flex w-full items-center gap-2 rounded-md px-2 py-2 text-left text-xs hover:bg-raised aria-selected:bg-raised disabled:opacity-40'
  const headingClass = 'px-2 pb-1 pt-1.5 text-[11px] font-medium text-muted'
  return (
    <div className="relative" ref={ref}>
      <div className="absolute right-0 z-30 mt-1 w-64 overflow-hidden rounded-xl border border-border bg-surface shadow-2xl">
        <div role="listbox" aria-label="Assignee" className="max-h-72 overflow-y-auto p-1">
          {/* biome-ignore lint/a11y/useSemanticElements: a listbox may only contain option and group children, so a fieldset would break the ARIA tree. */}
          <div role="group" aria-labelledby={membersHeading}>
            <p id={membersHeading} className={headingClass}>
              Workspace members
            </p>
            {roster.map((member) => {
              const name = member.display_name || member.email || member.user_id
              const current = !isCompanionAssignee(assignee) && assignee?.user_id === member.user_id
              return (
                <button
                  key={`member:${member.user_id}`}
                  type="button"
                  role="option"
                  aria-selected={current}
                  disabled={mutation.isPending}
                  onClick={() => mutation.mutate({ kind: 'member', userId: member.user_id })}
                  className={optionClass}
                >
                  <span className="min-w-0 flex-1 truncate">{name}</span>
                  {current && <Check className="size-3 shrink-0 text-primary" aria-hidden="true" />}
                </button>
              )
            })}
            {members.isSuccess && roster.length === 0 && (
              <p className="px-2.5 py-3 text-xs text-muted">No workspace members to assign.</p>
            )}
            {members.isLoading && <p className="px-2.5 py-3 text-xs text-muted">Loading members…</p>}
          </div>
          {companions.companions.length > 0 && (
            // biome-ignore lint/a11y/useSemanticElements: a listbox may only contain option and group children, so a fieldset would break the ARIA tree.
            <div role="group" aria-labelledby={companionsHeading} className="mt-1 border-t border-border pt-1">
              <p id={companionsHeading} className={headingClass}>
                Companion connections
              </p>
              {companions.companions.map((connection) => {
                const current = isCompanionAssignee(assignee) && assignee.companion_id === connection.id
                return (
                  <button
                    key={`companion:${connection.id}`}
                    type="button"
                    role="option"
                    aria-selected={current}
                    disabled={mutation.isPending}
                    onClick={() => mutation.mutate({ kind: 'companion', companionId: connection.id })}
                    className={optionClass}
                  >
                    <span className="min-w-0 flex-1 break-words">{companionLabel(connection.name)}</span>
                    {current && <Check className="size-3 shrink-0 text-primary" aria-hidden="true" />}
                  </button>
                )
              })}
            </div>
          )}
        </div>
        {companions.status === 'error' && (
          <p role="status" className="border-t border-border px-3 py-2 text-xs text-muted">
            Conveyor could not load Companion connections.
          </p>
        )}
        {assignee && (
          <button
            type="button"
            disabled={mutation.isPending}
            onClick={() => mutation.mutate({ kind: 'clear' })}
            className="w-full border-t border-border px-3 py-2 text-left text-xs text-muted transition-colors hover:bg-raised hover:text-foreground disabled:opacity-40"
          >
            Unassigned
          </button>
        )}
        {mutation.error != null && (
          <p role="alert" className="border-t border-border px-3 py-2 text-xs text-failure">
            {errorMessage(mutation.error, 'Could not update the assignee.')}
          </p>
        )}
      </div>
    </div>
  )
}

// One aligned row of the facts grid: dt and dd are sibling grid cells, so
// every label shares a column and the values line up.
function Fact({
  label,
  value,
  startRow,
  valueClassName,
}: {
  label: React.ReactNode
  value: React.ReactNode
  startRow?: boolean
  // Replaces the value's default truncation, for a value that lays out its
  // own truncating text beside a control.
  valueClassName?: string
}) {
  return (
    <>
      <dt className={cn('text-muted', startRow && 'col-start-1')}>{label}</dt>
      <dd className={cn('min-w-0 text-foreground', valueClassName ?? 'truncate')}>{value}</dd>
    </>
  )
}

// "feature" reads as "Feature": badges speak in sentence case.
function sentenceCase(value: string) {
  return value.charAt(0).toUpperCase() + value.slice(1).replaceAll('_', ' ')
}

// A GitHub pull-request URL reads as owner/repo#number; anything else keeps
// its path.
function forgeReference(url: string) {
  const match = /^https:\/\/github\.com\/([^/]+\/[^/]+)\/pull\/(\d+)/.exec(url)
  return match ? `${match[1]}#${match[2]}` : url.replace(/^https:\/\/github\.com\//, '')
}

// The agent prompt for the conveyor-work skill (req-agent-skills REQ-3) is the
// task title and the instruction, one blank line apart. It leaves the task body
// out: the agent reads it from its claimed work order. The instruction carries
// only what an agent cannot infer: the task, the selected workspace, and this
// dashboard's origin as the server.
function agentPrompt(item: ActivityItem, workspace: string): string {
  return [
    item.task.title,
    `Use the conveyor-work skill to work Conveyor task ${item.task.id} in workspace \`${workspace}\` on ${window.location.origin}.`,
  ].join('\n\n')
}

// One row: the label, a one-line preview of the prompt, a toggle, and the copy
// button. The toggle reveals the complete prompt the button copies, wrapped
// with its blank line kept, and a long unbroken token breaks anywhere rather
// than widening the row (component-web-task-surfaces, Agent prompt). It
// renders nothing until the workspace selection resolves.
export function TaskAgentPrompt({ item }: { item: ActivityItem }) {
  const { workspace } = useWorkspaceSelection()
  const [open, setOpen] = useState(false)
  const promptID = useId()
  if (item.checkout_available) {
    if (!workspace) return null
    const prompt = agentPrompt(item, workspace)
    // The instruction is the informative half: the title already heads the page.
    const preview = prompt.slice(prompt.indexOf('\n\n') + 2)
    return (
      <section aria-label="Agent prompt" className="w-full min-w-0 rounded-lg border border-border bg-surface">
        <div className="flex min-w-0 items-center gap-2 py-1 pr-1 pl-3">
          <Terminal className="size-3.5 shrink-0 text-faint" aria-hidden="true" />
          <span className="shrink-0 text-sm font-medium">Agent prompt</span>
          <span className="min-w-0 flex-1 truncate text-sm text-muted" data-agent-prompt-preview>
            {preview}
          </span>
          <button
            type="button"
            aria-expanded={open}
            aria-controls={promptID}
            aria-label={open ? 'Hide agent prompt' : 'Show agent prompt'}
            onClick={() => setOpen((value) => !value)}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-faint hover:bg-raised hover:text-foreground focus-visible:outline-2 focus-visible:outline-primary"
          >
            {open ? (
              <ChevronUp className="size-3.5" aria-hidden="true" />
            ) : (
              <ChevronDown className="size-3.5" aria-hidden="true" />
            )}
          </button>
          <CopyButton value={prompt} label="Copy agent prompt" />
        </div>
        <code
          id={promptID}
          hidden={!open}
          className="block border-t border-border px-3 py-2 font-mono text-[11px] leading-4 whitespace-pre-wrap wrap-anywhere text-muted"
        >
          {prompt}
        </code>
      </section>
    )
  }
  if (!item.checkout_guidance) return null
  return (
    <div className="flex max-w-xl items-start gap-2 rounded-md border border-border bg-surface px-2.5 py-1.5">
      <Terminal className="mt-0.5 size-3.5 shrink-0 text-faint" aria-hidden="true" />
      <p className="min-w-0 text-[11px] leading-5 text-muted">
        <span className="font-medium">Work on this locally</span> — {item.checkout_guidance}
      </p>
    </div>
  )
}
