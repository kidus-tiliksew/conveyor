import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { CheckCircle2, Plus, Save, Trash2 } from 'lucide-react'
import { type ReactNode, useEffect, useId, useMemo, useRef, useState } from 'react'
import {
  useCanCreateWorkspaces,
  useWorkspace,
  useWorkspaceCapability,
  useWorkspaceSelection,
} from '../components/app-shell'
import { CompanionsCard, useCompanionsController } from '../components/companions/companions-card'
import { CompanionActDialogs } from '../components/companions/connection-actions'
import { CompanionSecretDialog } from '../components/companions/secret-dialog'
import { EnvironmentsPanel } from '../components/environment/environments-panel'
import { DecisionModeSection } from '../components/settings/decision-mode'
import { Badge } from '../components/ui/badge'
import { Button } from '../components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../components/ui/card'
import { Input, Select } from '../components/ui/input'
import { PageHeader } from '../components/ui/page-header'
import { Switch } from '../components/ui/switch'
import { Tabs, tabPanelProps } from '../components/ui/tabs'
import { ArchiveWorkspace } from '../components/workspace/archive-workspace'
import { Field } from '../components/workspace/field'
import { MembersSection } from '../components/workspace/members-section'
import { VerificationKitProposals } from '../components/workspace/verification-kit-proposals'
import { VerificationKits } from '../components/workspace/verification-kits'
import { VerificationSettings } from '../components/workspace/verification-settings'
import {
  ConfigValidationError,
  fetchWorkspaceConfig,
  installWorkspaceRepository,
  RepositoryInstallError,
  updateWorkspaceConfig,
} from '../lib/api'
import { planStateLabels } from '../lib/contracts'
import { decisionModesQueryKey } from '../lib/query-keys'
import { githubSlug } from '../lib/repository'
import type {
  ConfigWarning,
  ExecutionPolicy,
  LaterRoundReview,
  RepositoryInstallTask,
  RiskMode,
  RiskTier,
  RiskTierTable,
  WorkspaceConfigDocument,
  WorkspaceConfigRepo,
  WorkspaceRefreshReview,
} from '../lib/types'
import { cn } from '../lib/utils'

// The selected tab is page state, never part of the address, so every
// navigation to this page opens on General, the first tab. The page reads no
// `tab` query value, so `?tab=workers` and any other value also open General,
// and it never writes one. Conveyor has no workers, so no tab, badge, or
// panel describes them (DEC-131(1)).
type TabId = 'general' | 'policy' | 'verification' | 'environments' | 'members'

const TABS: Array<{ id: TabId; label: string }> = [
  { id: 'general', label: 'General' },
  { id: 'policy', label: 'Policy' },
  { id: 'verification', label: 'Verification' },
  // Environments are their own records, not part of the configuration draft,
  // so the tab has no dirty or error marker (component-environments
  // invariant 18).
  { id: 'environments', label: 'Environments' },
  { id: 'members', label: 'Members' },
]

// Which tab owns a config section, for dirty markers and validation-error routing.
// The verify_stage switch lives in execution but belongs to the Verification
// tab, so the policy slice compares execution without it.
const TAB_SLICES: Record<Exclude<TabId, 'members' | 'environments'>, (document: WorkspaceConfigDocument) => unknown> = {
  general: (document) => [
    document.work_order_queue_timeout,
    withoutInstallMetadata(document.repos),
    document.monitor,
    document.issue_publication?.enabled ?? false,
    document.auto_crate_branch ?? false,
  ],
  policy: (document) => {
    const { verify_stage: _verify, ...execution } = document.execution
    return [
      document.max_bounces,
      document.stage_timeouts,
      document.review,
      document.later_round_review ?? 'delta',
      document.refresh_review ?? 'delta',
      document.advisory_polish_skip_review ?? false,
      document.advisory_polish_max_lines ?? 200,
      execution,
      document.risk_policy ?? null,
    ]
  },
  verification: (document) => [document.execution.verify_stage ?? false],
}

// A draft repository row's identity, kept at the same index as the draft's
// repos. `saved` is the row as the configuration read served it, or null for a
// row added on this page. A rename keeps the row saved, and an install result
// reaches a row by its saved name, never by its index or its editable name
// (req-repository-onboarding AC-3.4; component-web-dashboard invariant 32).
interface RepoRow {
  key: number
  saved: { name: string; url: string; base: string } | null
}

interface Draft {
  document: WorkspaceConfigDocument
  rows: RepoRow[]
}

type WorkspaceConfigRead = Awaited<ReturnType<typeof fetchWorkspaceConfig>>

// What one saved row's install action shows after its last press.
interface InstallState {
  pending?: boolean
  notice?: string
  error?: string
}

let nextRowKey = 0

function draftFrom(document: WorkspaceConfigDocument): Draft {
  const copy = structuredClone(document)
  copy.repos = copy.repos ?? []
  return {
    document: copy,
    rows: copy.repos.map((repo) => ({ key: nextRowKey++, saved: { name: repo.name, url: repo.url, base: repo.base } })),
  }
}

// The install opt-in and the install task are not configuration: neither
// marks a tab dirty or tells one configuration read from another.
function withoutInstallMetadata(repos: WorkspaceConfigRepo[] | null | undefined) {
  return (repos ?? []).map(({ install_task: _task, install_conveyor: _optIn, ...repo }) => repo)
}

function configurationOf(document: WorkspaceConfigDocument) {
  return JSON.stringify({ ...document, repos: withoutInstallMetadata(document.repos) })
}

// Merges install tasks into the saved draft rows they name, by each row's saved
// name, and keeps every other draft edit. A row added on this page never takes
// a task, even when its name matches.
function withInstallTasks(draft: Draft, repos: Array<Pick<WorkspaceConfigRepo, 'name' | 'install_task'>>): Draft {
  const tasks = new Map(repos.map((repo) => [repo.name, repo.install_task]))
  let changed = false
  const next = draft.document.repos.map((repo, index) => {
    const saved = draft.rows[index]?.saved
    if (!saved || !tasks.has(saved.name)) return repo
    const task = tasks.get(saved.name)
    if (repo.install_task?.id === task?.id && repo.install_task?.state === task?.state) return repo
    changed = true
    const { install_task: _previous, ...entry } = repo
    return task ? { ...entry, install_task: task } : entry
  })
  return changed ? { ...draft, document: { ...draft.document, repos: next } } : draft
}

// The save payload: no row carries its install task, and only a checked row
// added on this page sends install_conveyor true (req-repository-onboarding
// AC-3.1, AC-3.2).
function writeDocument({ document, rows }: Draft): WorkspaceConfigDocument {
  return withoutLegacyPlanKey({
    ...document,
    repos: document.repos.map((repo, index) => {
      const { install_task: _task, install_conveyor: optIn, ...entry } = repo
      return rows[index]?.saved === null && optIn === true ? { ...entry, install_conveyor: true } : entry
    }),
  })
}

function tabForField(field: string): TabId {
  if (/^(work_order_queue_timeout|repos|monitor|issue_publication|auto_crate_branch)/.test(field)) return 'general'
  if (/^execution\.verify_stage/.test(field)) return 'verification'
  return 'policy'
}

export function WorkspacePage() {
  const canManageWorkspace = useWorkspaceCapability('manage_workspace')
  // Creating another workspace follows the caller's own right; editing the
  // selected workspace keeps manage_workspace (component-web-dashboard).
  const canCreateWorkspaces = useCanCreateWorkspaces()
  const queryClient = useQueryClient()
  const { workspace } = useWorkspaceSelection()
  const { data: snapshot } = useWorkspace()
  // The Companions controller lives at page level, outside the
  // capability-gated settings, so a tab switch, a configuration read, or a
  // lost capability never drops a one-time secret already on the screen
  // (component-companions v2; req-companion-connections AC-5.2).
  const companions = useCompanionsController({ workspace, canManage: canManageWorkspace })
  // Install requests in flight. A configuration read waits for all of them,
  // so a read that starts during a request cannot serve the state from before
  // the task was filed.
  const installsInFlight = useRef(new Set<Promise<void>>())
  const query = useQuery({
    queryKey: ['workspace-config', workspace],
    queryFn: async () => {
      while (installsInFlight.current.size > 0) await Promise.allSettled([...installsInFlight.current])
      return fetchWorkspaceConfig(workspace)
    },
    enabled: Boolean(workspace),
  })
  const [tab, setTab] = useState<TabId>('general')
  const tabsId = useId()
  const [edit, setEdit] = useState<Draft | null>(null)
  const draft = edit?.document ?? null
  const [saved, setSaved] = useState('')
  const [installs, setInstalls] = useState<Record<string, InstallState>>({})
  // One generation per saved repository name. A workspace change starts a new
  // map, so a result for the old workspace or an older press changes nothing.
  const installGenerations = useRef(new Map<string, number>())
  const previousRead = useRef<{ workspace: string; data: WorkspaceConfigRead } | null>(null)
  useEffect(() => {
    const before = previousRead.current
    const data = query.data
    previousRead.current = data ? { workspace, data } : null
    if (!data) {
      setEdit(null)
      return
    }
    // A read that differs from the previous one only in install tasks merges
    // them into the draft and keeps every edit. Any other read replaces the
    // draft, as it always has.
    if (before?.workspace === workspace && configurationOf(before.data.document) === configurationOf(data.document)) {
      setEdit((current) => current && withInstallTasks(current, data.document.repos))
      return
    }
    setEdit(draftFrom(data.document))
  }, [query.data, workspace])
  useEffect(() => {
    installGenerations.current = new Map()
    setInstalls({})
  }, [workspace])
  const save = useMutation({
    mutationFn: () => updateWorkspaceConfig(workspace, writeDocument(edit!), query.data!.version),
    onSuccess: (receipt) => {
      queryClient.setQueryData(['workspace-config', workspace], receipt)
      void queryClient.invalidateQueries({ queryKey: ['workspace', workspace] })
      // The approvals of new tasks come from this document and the mode.
      void queryClient.invalidateQueries({ queryKey: decisionModesQueryKey(workspace) })
      setEdit(draftFrom(receipt.document))
      setSaved(`Recorded config.updated event ${receipt.event_id} · version ${receipt.version}`)
    },
  })
  const installPending = Object.values(installs).some((state) => state.pending)

  // Files one install task for the saved repository `name`. The returned task,
  // or the existing one a 409 names, goes into the cache and the draft without
  // a configuration read, because filing a task does not change the
  // configuration (req-repository-onboarding AC-3.3, AC-3.4, AC-3.7;
  // component-web-dashboard invariant 32).
  const install = async (name: string) => {
    const generations = installGenerations.current
    const generation = (generations.get(name) ?? 0) + 1
    generations.set(name, generation)
    setInstalls((current) => ({ ...current, [name]: { pending: true } }))
    let release = () => {}
    const request = new Promise<void>((resolve) => {
      release = resolve
    })
    installsInFlight.current.add(request)
    try {
      await queryClient.cancelQueries({ queryKey: ['workspace-config', workspace] })
      let task: RepositoryInstallTask | undefined
      let outcome: InstallState = {}
      try {
        task = (await installWorkspaceRepository(workspace, name)).install_task
      } catch (error) {
        if (error instanceof RepositoryInstallError && error.installTask) {
          task = error.installTask
          outcome = { notice: error.message }
        } else {
          outcome = { error: error instanceof Error ? error.message : String(error) }
        }
      }
      if (installGenerations.current !== generations || generations.get(name) !== generation) return
      if (task) {
        const patch = [{ name, install_task: task }]
        queryClient.setQueryData<WorkspaceConfigRead>(['workspace-config', workspace], (current) =>
          current
            ? {
                ...current,
                document: {
                  ...current.document,
                  repos: current.document.repos.map((repo) =>
                    repo.name === name ? { ...repo, install_task: task } : repo,
                  ),
                },
              }
            : current,
        )
        setEdit((current) => current && withInstallTasks(current, patch))
      }
      setInstalls((current) => ({ ...current, [name]: outcome }))
    } finally {
      installsInFlight.current.delete(request)
      release()
    }
  }

  const setDraft = (value: WorkspaceConfigDocument) => {
    setEdit((current) => current && { ...current, document: value })
    setSaved('')
  }
  const setRepos = (repos: WorkspaceConfigRepo[], rows: RepoRow[]) => {
    setEdit((current) => current && { document: { ...current.document, repos }, rows })
    setSaved('')
  }
  const serverDocument = query.data?.document
  const dirtyTabs = useMemo(() => {
    if (!draft || !serverDocument) return [] as TabId[]
    return (Object.keys(TAB_SLICES) as Array<Exclude<TabId, 'members' | 'environments'>>).filter(
      (id) => JSON.stringify(TAB_SLICES[id](draft)) !== JSON.stringify(TAB_SLICES[id](serverDocument)),
    )
  }, [draft, serverDocument])
  const errorTabs = useMemo(() => {
    if (!(save.error instanceof ConfigValidationError)) return [] as TabId[]
    return [...new Set(save.error.fields.map((field) => tabForField(field.field)))]
  }, [save.error])

  return (
    <div className="flex h-full min-h-0 flex-col">
      <PageHeader title="Workspace" badge={draft && <Badge variant="mono">{draft.workspace}</Badge>}>
        {canCreateWorkspaces && (
          <Link to="/workspaces/new">
            <Button variant="secondary" size="sm" tabIndex={-1}>
              <Plus />
              New workspace
            </Button>
          </Link>
        )}
      </PageHeader>
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-5xl px-4 pb-24 pt-6 sm:px-6">
          {!workspace && (
            <Card className="mt-6">
              <CardHeader>
                <CardTitle>No workspace selected</CardTitle>
              </CardHeader>
              <CardContent>
                {canCreateWorkspaces ? (
                  <p className="text-sm text-muted">
                    Pick a workspace from the left rail, or{' '}
                    <Link to="/workspaces/new" className="text-primary hover:underline">
                      create one
                    </Link>{' '}
                    to get started.
                  </p>
                ) : (
                  <p className="text-sm text-muted">Pick a workspace from the left rail to get started.</p>
                )}
              </CardContent>
            </Card>
          )}

          {/* Every member reads the mode. It saves apart from the draft below,
              and it needs another permission. */}
          {workspace && (
            <div className="mb-6">
              <DecisionModeSection workspace={workspace} level="workspace" id={workspace} />
            </div>
          )}

          {draft && canManageWorkspace ? (
            <>
              {/* When the tabs exceed a phone width, the row scrolls inside itself. */}
              <Tabs
                id={tabsId}
                aria-label="Workspace settings"
                items={TABS.map((entry) => {
                  const dirty = dirtyTabs.includes(entry.id)
                  const errored = errorTabs.includes(entry.id)
                  return {
                    id: entry.id,
                    label: (
                      <>
                        {entry.label}
                        {(dirty || errored) && (
                          <span
                            title={errored ? 'Validation errors' : 'Unsaved changes'}
                            className={cn('ml-0.5 size-1.5 rounded-full', errored ? 'bg-failure' : 'bg-attention-dot')}
                          />
                        )}
                      </>
                    ),
                  }
                })}
                value={tab}
                onChange={setTab}
              />

              <div {...tabPanelProps(tabsId, tab)} className="pt-5">
                {tab === 'general' && (
                  <div className="space-y-4">
                    <GeneralTab
                      draft={draft}
                      setDraft={setDraft}
                      errors={save.error instanceof ConfigValidationError ? save.error.fields : []}
                      repositories={
                        <RepositoriesCard
                          workspace={workspace}
                          repos={draft.repos}
                          rows={edit!.rows}
                          setRepos={setRepos}
                          errors={save.error instanceof ConfigValidationError ? save.error.fields : []}
                          installs={installs}
                          installBlocked={save.isPending}
                          onInstall={(name) => void install(name)}
                          refreshFailed={query.isRefetchError}
                          onRefresh={() => void query.refetch()}
                        />
                      }
                    />
                    {/* Companion connections are their own records, not part of the
                      configuration draft, so the card has no save or dirty state. */}
                    <CompanionsCard controller={companions} />
                  </div>
                )}
                {tab === 'policy' && (
                  <PolicyTab
                    draft={draft}
                    setDraft={setDraft}
                    errors={save.error instanceof ConfigValidationError ? save.error.fields : []}
                    warnings={query.data?.warnings ?? []}
                    riskChanged={
                      JSON.stringify(draft.risk_policy ?? null) !== JSON.stringify(serverDocument?.risk_policy ?? null)
                    }
                  />
                )}
                {tab === 'verification' && (
                  <div className="space-y-4">
                    <VerificationSettings draft={draft} setDraft={setDraft} />
                    <VerificationKitProposals key={`proposals:${workspace}`} workspace={workspace} />
                    <VerificationKits key={workspace} workspace={workspace} />
                  </div>
                )}
                {/* Mounted only on its tab and keyed by workspace, so its
                    reads, timer, and dialogs end when the tab or the
                    workspace changes. Branch fields follow the saved
                    configuration's repositories. */}
                {tab === 'environments' && (
                  <EnvironmentsPanel
                    key={workspace}
                    workspace={workspace}
                    canManage
                    repositories={(serverDocument?.repos ?? []).map((repo) => repo.name)}
                  />
                )}
                {tab === 'members' && <MembersSection />}
              </div>

              {(save.error || saved || dirtyTabs.length > 0) && (
                <div className="pointer-events-none sticky bottom-4 mt-6 flex justify-center">
                  <div className="pointer-events-auto w-full max-w-2xl space-y-2">
                    {save.error ? (
                      <div className="rounded-lg border border-failure/30 bg-failure-soft p-3 text-sm text-failure shadow-lg">
                        <p>{save.error instanceof ConfigValidationError ? save.error.message : String(save.error)}</p>
                        {save.error instanceof ConfigValidationError &&
                          save.error.fields.map((field) => (
                            <p key={field.field} className="mt-1 font-mono text-xs">
                              {field.field}: {field.message}
                            </p>
                          ))}
                      </div>
                    ) : null}
                    {saved && dirtyTabs.length === 0 && !save.error && (
                      <p className="flex items-center gap-2 rounded-lg border border-positive/30 bg-positive-soft p-3 text-sm text-positive shadow-lg">
                        <CheckCircle2 className="size-4" />
                        {saved}
                      </p>
                    )}
                    {dirtyTabs.length > 0 && (
                      <div className="flex items-center gap-3 rounded-lg border border-edge bg-card py-2 pl-4 pr-2 shadow-lg">
                        <p className="text-sm">
                          <span className="font-medium">Unsaved changes</span>{' '}
                          <span className="text-faint">
                            · {dirtyTabs.map((id) => TABS.find((entry) => entry.id === id)!.label).join(', ')}
                          </span>
                        </p>
                        <div className="ml-auto flex gap-2">
                          <Button
                            size="sm"
                            variant="ghost"
                            onClick={() => {
                              setEdit(draftFrom(serverDocument!))
                              save.reset()
                              setSaved('')
                            }}
                          >
                            Discard
                          </Button>
                          <Button size="sm" disabled={save.isPending || installPending} onClick={() => save.mutate()}>
                            <Save />
                            Save changes
                          </Button>
                        </div>
                      </div>
                    )}
                  </div>
                </div>
              )}
            </>
          ) : snapshot ? (
            // Configuration is an operator surface, so a member reaching this page
            // gets the read-only summary. The member list belongs beside it: every
            // member may see who else is here, without the management controls.
            <>
              <ReadOnly
                snapshot={snapshot}
                configuration={query.data?.document}
                refreshFailed={query.isRefetchError}
                onRefresh={() => void query.refetch()}
              />
              {workspace && (
                <div className="mt-4 space-y-4">
                  <VerificationKitProposals key={`proposals:${workspace}`} workspace={workspace} />
                  <VerificationKits key={workspace} workspace={workspace} />
                </div>
              )}
              {/* Every member who may view the workspace reads its
                  environments, without the controls (req-environments
                  AC-1.8). */}
              {workspace && (
                <div className="mt-6">
                  <EnvironmentsPanel key={workspace} workspace={workspace} canManage={false} repositories={[]} />
                </div>
              )}
              <div className="mt-4">
                <MembersSection />
              </div>
            </>
          ) : null}
          {/* Outside the draft above, so it takes no part in Save changes. A
              save that still runs would act on the workspace that goes away. */}
          {workspace && canManageWorkspace && (
            <ArchiveWorkspace key={workspace} workspace={workspace} saving={save.isPending} />
          )}
        </div>
      </div>
      <CompanionActDialogs controller={companions} />
      <CompanionSecretDialog controller={companions} />
    </div>
  )
}

function monitorDraft(
  draft: WorkspaceConfigDocument,
  patch: Partial<NonNullable<WorkspaceConfigDocument['monitor']>>,
): NonNullable<WorkspaceConfigDocument['monitor']> {
  return {
    enabled: draft.monitor?.enabled ?? false,
    repositories: draft.monitor?.repositories ?? [],
    poll_interval: draft.monitor?.poll_interval ?? '1m',
    startup_window: draft.monitor?.startup_window ?? '24h',
    merge_deferral_bound: draft.monitor?.merge_deferral_bound,
    ...patch,
  }
}

function GeneralTab({
  draft,
  setDraft,
  errors,
  repositories,
}: {
  errors: Array<{ field: string; message: string }>
  draft: WorkspaceConfigDocument
  setDraft: (value: WorkspaceConfigDocument) => void
  repositories: ReactNode
}) {
  const update = (change: Partial<WorkspaceConfigDocument>) => setDraft({ ...draft, ...change })
  return (
    <div className="space-y-4">
      <Card>
        <CardHeader>
          <CardTitle>Basics</CardTitle>
        </CardHeader>
        <CardContent>
          <Field
            label="Work-order queue timeout"
            hint="How long a work order may wait in the queue before it is marked stalled."
          >
            <Input
              className="max-w-48"
              value={draft.work_order_queue_timeout}
              onChange={(event) => update({ work_order_queue_timeout: event.target.value })}
              placeholder="24h"
            />
          </Field>
        </CardContent>
      </Card>
      {repositories}
      <Card>
        <CardHeader>
          <CardTitle>Repository monitor</CardTitle>
          <Switch
            aria-label="Enable repository monitor"
            checked={draft.monitor?.enabled ?? false}
            onChange={(enabled) =>
              update({
                monitor: monitorDraft(draft, { enabled }),
              })
            }
          />
        </CardHeader>
        <CardContent className="space-y-3">
          <p className="text-xs leading-5 text-muted">
            Observe selected GitHub repositories for post-merge failures and changes outside Conveyor. Signals always
            create ordinary gated tasks; the monitor cannot implement, review, merge, or deploy them.
          </p>
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Poll interval">
              <Input
                value={draft.monitor?.poll_interval ?? '1m'}
                onChange={(event) =>
                  update({
                    monitor: monitorDraft(draft, { poll_interval: event.target.value }),
                  })
                }
              />
            </Field>
            <Field label="Startup reconciliation window">
              <Input
                value={draft.monitor?.startup_window ?? '24h'}
                onChange={(event) =>
                  update({
                    monitor: monitorDraft(draft, { startup_window: event.target.value }),
                  })
                }
              />
            </Field>
            <Field
              label="Merge deferral bound"
              hint="How long to skip direct pushes and external merges while a Conveyor merge is in flight. Leave empty to derive min(10m, startup window − poll − 5s)."
            >
              <Input
                value={draft.monitor?.merge_deferral_bound ?? ''}
                placeholder="auto"
                onChange={(event) =>
                  update({
                    monitor: monitorDraft(draft, { merge_deferral_bound: event.target.value || undefined }),
                  })
                }
              />
            </Field>
          </div>
          <div>
            <p className="mb-2 text-xs font-medium text-muted">Monitored repositories</p>
            <div className="flex flex-wrap gap-2">
              {draft.repos.map((repo) => {
                const selected = draft.monitor?.repositories.includes(repo.name) ?? false
                return (
                  <label
                    key={repo.name}
                    className="flex items-center gap-2 rounded border border-border px-3 py-2 text-xs"
                  >
                    <input
                      type="checkbox"
                      checked={selected}
                      onChange={(event) => {
                        const repositories = event.target.checked
                          ? [...(draft.monitor?.repositories ?? []), repo.name]
                          : (draft.monitor?.repositories ?? []).filter((name) => name !== repo.name)
                        update({
                          monitor: monitorDraft(draft, { repositories }),
                        })
                      }}
                    />
                    {repo.name || 'Unnamed repository'}
                  </label>
                )
              })}
            </div>
          </div>
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Issue publication</CardTitle>
          <Switch
            aria-label="Publish GitHub issues for approved plans"
            checked={draft.issue_publication?.enabled ?? false}
            onChange={(enabled) => update({ issue_publication: { ...draft.issue_publication, enabled } })}
          />
        </CardHeader>
        <CardContent>
          <p className="text-xs leading-5 text-muted">
            Publish GitHub issues for approved plans. Only plans approved after this is turned on get an issue. Turning
            it off creates no further issues and leaves published ones unchanged.
          </p>
        </CardContent>
      </Card>
      {/* Off by default (req-crates AC-7.7; component-web-dashboard
          invariant 33; DEC-164). */}
      <Card>
        <CardHeader>
          <CardTitle>Crates</CardTitle>
          <Switch
            aria-label="Auto-generate crate branch"
            checked={draft.auto_crate_branch ?? false}
            onChange={(enabled) => update({ auto_crate_branch: enabled })}
          />
        </CardHeader>
        <CardContent className="space-y-2">
          <p className="text-xs leading-5 text-muted">
            New crates without a branch get a crate/* branch. You can change or clear it. Existing crates keep their
            branch.
          </p>
          {errors
            .filter((error) => error.field === 'auto_crate_branch' || error.field.startsWith('auto_crate_branch.'))
            .map((error) => (
              <p key={error.field} role="alert" className="text-xs text-failure">
                {error.message}
              </p>
            ))}
        </CardContent>
      </Card>
    </div>
  )
}

const installHint = "File a task to add agent instructions and Conveyor's skills as a pull request."

// The Repositories card of the General tab. A row added on this page offers an
// unchecked opt-in. A saved row offers no persistent switch: it shows its
// latest install task and, when it has none or that task is closed, a one-shot
// install action (req-repository-onboarding AC-3.2, AC-3.4, AC-3.7;
// component-web-dashboard invariant 32).
function RepositoriesCard({
  workspace,
  repos,
  rows,
  setRepos,
  errors,
  installs,
  installBlocked,
  onInstall,
  refreshFailed,
  onRefresh,
}: {
  workspace: string
  repos: WorkspaceConfigRepo[]
  rows: RepoRow[]
  setRepos: (repos: WorkspaceConfigRepo[], rows: RepoRow[]) => void
  errors: Array<{ field: string; message: string }>
  installs: Record<string, InstallState>
  installBlocked: boolean
  onInstall: (name: string) => void
  refreshFailed: boolean
  onRefresh: () => void
}) {
  const updateRepo = (index: number, change: Partial<WorkspaceConfigRepo>) => {
    const next = [...repos]
    next[index] = { ...next[index], ...change }
    setRepos(next, rows)
  }
  return (
    <Card>
      <CardHeader>
        <CardTitle>Repositories</CardTitle>
        <Button
          size="sm"
          variant="secondary"
          onClick={() =>
            setRepos(
              [...repos, { name: '', url: '', base: 'main', install_conveyor: false }],
              [...rows, { key: nextRowKey++, saved: null }],
            )
          }
        >
          <Plus />
          Add repository
        </Button>
      </CardHeader>
      <CardContent className="space-y-3">
        {refreshFailed && (
          <RefreshFailed
            message="Conveyor could not read the configuration again. This page keeps your unsaved edits."
            onRefresh={onRefresh}
          />
        )}
        {repos.map((repo, index) => {
          const row = rows[index]
          const saved = row?.saved ?? null
          const state = saved ? installs[saved.name] : undefined
          const locked = Boolean(state?.pending)
          return (
            <div
              key={row?.key ?? `index-${index}`}
              data-testid="repository-row"
              className="grid items-start gap-3 border-t border-border py-3 first:border-t-0 first:pt-0 md:grid-cols-[minmax(0,1fr)_minmax(0,1.6fr)_6.5rem_auto]"
            >
              <Field label="Name">
                <Input
                  value={repo.name}
                  disabled={locked}
                  onChange={(event) => updateRepo(index, { name: event.target.value })}
                />
              </Field>
              <Field label="URL">
                <Input
                  aria-label="URL"
                  value={repo.url}
                  disabled={locked}
                  onChange={(event) => updateRepo(index, { url: event.target.value, github: undefined })}
                />
                {githubSlug(repo.url) && (
                  <span className="mt-1 block truncate text-xs text-faint">
                    GitHub slug: {repo.github ?? githubSlug(repo.url)}
                  </span>
                )}
              </Field>
              <Field label="Base">
                <Input
                  value={repo.base}
                  disabled={locked}
                  onChange={(event) => updateRepo(index, { base: event.target.value })}
                />
              </Field>
              <Button
                size="icon"
                variant="ghost"
                className="self-end hover:text-failure"
                aria-label={`Remove repository ${repo.name || index + 1}`}
                disabled={locked}
                onClick={() =>
                  setRepos(
                    repos.filter((_, i) => i !== index),
                    rows.filter((_, i) => i !== index),
                  )
                }
              >
                <Trash2 />
              </Button>
              <div className="space-y-1 md:col-span-4">
                {saved ? (
                  <SavedRepositoryInstall
                    workspace={workspace}
                    task={repo.install_task}
                    edited={repo.name !== saved.name || repo.url !== saved.url || repo.base !== saved.base}
                    state={state}
                    blocked={installBlocked}
                    onInstall={() => onInstall(saved.name)}
                  />
                ) : (
                  <NewRepositoryInstall
                    checked={repo.install_conveyor === true}
                    onChange={(checked) => updateRepo(index, { install_conveyor: checked })}
                  />
                )}
              </div>
              {errors
                .filter((error) => error.field === `repos[${index}]` || error.field.startsWith(`repos[${index}].`))
                .map((error) => (
                  <p key={error.field} role="alert" className="text-xs text-failure md:col-span-4">
                    {error.message}
                  </p>
                ))}
            </div>
          )
        })}
        {repos.length === 0 && <p className="text-sm text-faint">No repositories yet.</p>}
      </CardContent>
    </Card>
  )
}

// Unchecked until the person checks it. A save sends it once, for this row
// only (req-repository-onboarding AC-3.1, AC-3.2).
function NewRepositoryInstall({ checked, onChange }: { checked: boolean; onChange: (checked: boolean) => void }) {
  const hintId = useId()
  return (
    <div>
      <label className="flex items-center gap-2 text-sm font-medium">
        <input
          type="checkbox"
          checked={checked}
          aria-describedby={hintId}
          onChange={(event) => onChange(event.target.checked)}
        />
        Install Conveyor
      </label>
      <p id={hintId} className="pl-6 text-xs text-muted">
        {installHint}
      </p>
    </div>
  )
}

// An open or merged task shows only its link and state. A closed task adds
// "Retry install", and no task shows "Install Conveyor". Unsaved name, URL, or
// base edits disable the action until the row is saved
// (req-repository-onboarding AC-3.4, AC-3.7).
function SavedRepositoryInstall({
  workspace,
  task,
  edited,
  state,
  blocked,
  onInstall,
}: {
  workspace: string
  task?: RepositoryInstallTask
  edited: boolean
  state?: InstallState
  blocked: boolean
  onInstall: () => void
}) {
  const hintId = useId()
  const offered = !task || task.state === 'closed'
  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        {task && <InstallTaskLink workspace={workspace} task={task} />}
        {offered && (
          <Button
            size="sm"
            variant="secondary"
            aria-describedby={hintId}
            disabled={edited || blocked || Boolean(state?.pending)}
            onClick={onInstall}
          >
            {task ? 'Retry install' : 'Install Conveyor'}
          </Button>
        )}
      </div>
      {offered && (
        <p id={hintId} className="text-xs text-muted">
          {edited ? "Save this repository's changes before you install Conveyor." : installHint}
        </p>
      )}
      {state?.pending && (
        <p role="status" className="text-xs text-muted">
          Conveyor is filing the install task.
        </p>
      )}
      {state?.notice && (
        <p role="status" className="text-xs text-muted">
          {state.notice}
        </p>
      )}
      {state?.error && (
        <p role="alert" className="text-xs text-failure">
          {state.error}
        </p>
      )}
    </>
  )
}

function InstallTaskLink({ workspace, task }: { workspace: string; task: RepositoryInstallTask }) {
  return (
    <span
      className="flex flex-wrap items-center gap-2 border-l border-border pl-2 text-xs"
      title={`Install task ${task.id}: ${task.state}`}
    >
      <span className="text-muted">Install task</span>
      <Link
        to="/w/$workspaceId/tasks/$taskId"
        params={{ workspaceId: workspace, taskId: task.id }}
        className="font-mono text-primary hover:underline"
      >
        {task.id}
      </Link>
      <Badge>{task.state}</Badge>
    </span>
  )
}

// A failed background read keeps the last configuration and every draft edit.
function RefreshFailed({ message, onRefresh }: { message: string; onRefresh: () => void }) {
  return (
    <div
      role="status"
      className="flex flex-wrap items-center gap-2 rounded-md border border-attention/30 bg-attention-soft p-2 text-xs text-attention"
    >
      <span>{message}</span>
      <Button size="sm" variant="ghost" onClick={onRefresh}>
        Try again
      </Button>
    </div>
  )
}

// The Policy tab binds execution.default_plan_state and never the retired
// execution.spec_approval key (component-web-dashboard invariant 33;
// req-task-plan-state AC-2.1, AC-3.5; DEC-125(7)).
const defaultPlanStates = ['needed', 'not_required'] as const

// The value the configuration read serves. A document that states neither key
// takes the server's own default, Planning needed (component-runtime
// invariant 39); the legacy alias is read only when the key is absent.
function servedDefaultPlanState(execution: ExecutionPolicy): ExecutionPolicy['default_plan_state'] {
  if (execution.default_plan_state) return execution.default_plan_state
  const legacy = (execution as { spec_approval?: unknown }).spec_approval
  return legacy === false ? 'not_required' : 'needed'
}

// A save writes default_plan_state and never spec_approval, whatever the read
// carried.
function withoutLegacyPlanKey(document: WorkspaceConfigDocument): WorkspaceConfigDocument {
  const { spec_approval: _legacy, ...execution } = document.execution as ExecutionPolicy & { spec_approval?: unknown }
  return { ...document, execution: { ...execution, default_plan_state: servedDefaultPlanState(document.execution) } }
}

const productOnlyApprovals = [
  {
    key: 'product_only_plan_approval',
    label: 'Plan approval',
    hint: 'An agent writes a plan, and a person approves it before the work starts',
  },
  {
    key: 'product_only_merge_approval',
    label: 'Merge approval',
    hint: 'A person approves the reviewed change before it merges',
  },
] as const

function PolicyTab({
  draft,
  setDraft,
  errors,
  warnings,
  riskChanged,
}: {
  draft: WorkspaceConfigDocument
  setDraft: (value: WorkspaceConfigDocument) => void
  errors: Array<{ field: string; message: string }>
  warnings: ConfigWarning[]
  riskChanged: boolean
}) {
  const update = (change: Partial<WorkspaceConfigDocument>) => setDraft({ ...draft, ...change })
  const updateStageTimeout = (stage: 'spec' | 'implement' | 'review', value: string) =>
    update({ stage_timeouts: { ...draft.stage_timeouts, [stage]: value } })
  const productOnlyId = useId()
  const seatCount = draft.review.seats.length
  const laterRoundReview: LaterRoundReview = draft.later_round_review ?? 'delta'
  const refreshReview: WorkspaceRefreshReview = draft.refresh_review ?? 'delta'
  return (
    <div className="space-y-4">
      <Card>
        <CardHeader className="flex-wrap">
          <CardTitle>Pipeline policy</CardTitle>
          <span className="text-xs text-faint">Defaults are frozen onto each task at intake.</span>
        </CardHeader>
        <CardContent className="grid gap-x-6 gap-y-5 md:grid-cols-2">
          <div className="space-y-3">
            <div className="max-w-xs">
              <Field
                label="Default plan state"
                hint="The plan state a new task takes when it is filed with neither a plan state nor a plan. Existing tasks keep theirs."
              >
                <Select
                  aria-label="Default plan state"
                  value={servedDefaultPlanState(draft.execution)}
                  onChange={(event) =>
                    update({
                      execution: {
                        ...draft.execution,
                        default_plan_state: event.target.value as ExecutionPolicy['default_plan_state'],
                      },
                    })
                  }
                >
                  {defaultPlanStates.map((state) => (
                    <option key={state} value={state}>
                      {planStateLabels[state]}
                    </option>
                  ))}
                </Select>
              </Field>
              <p className="mt-1 text-xs text-faint">New tasks only. No existing task's plan state changes.</p>
            </div>
            <div className="flex items-center gap-3">
              <Switch
                aria-label="Merge approval"
                checked={draft.execution.merge_approval}
                onChange={(checked) => update({ execution: { ...draft.execution, merge_approval: checked } })}
              />
              <div>
                <p className="text-sm font-medium">Pause before merge</p>
                <p className="text-xs text-faint">Require operator approval before the reviewed change lands</p>
              </div>
            </div>
            {/* biome-ignore lint/a11y/useSemanticElements: a fieldset resets the spacing that this column sets */}
            <div role="group" aria-labelledby={productOnlyId} className="space-y-3 border-y border-border py-3">
              <div>
                <p id={productOnlyId} className="text-sm font-medium">
                  Product-only mode
                </p>
                <p className="text-xs text-faint">
                  New tasks in this decision mode skip both approvals above. Turn one on to keep it. The risk policy can
                  still require people to approve a merge.
                </p>
              </div>
              {productOnlyApprovals.map(({ key, label, hint }) => (
                <div key={key} className="flex items-center gap-3">
                  <Switch
                    aria-label={`${label} in Product-only mode`}
                    checked={draft.execution[key] ?? false}
                    onChange={(checked) => {
                      // Off omits the key, as the server serves it, so the draft reads as unchanged.
                      const { [key]: _previous, ...execution } = draft.execution
                      update({ execution: checked ? { ...execution, [key]: true } : execution })
                    }}
                  />
                  <div>
                    <p className="text-sm font-medium">{label}</p>
                    <p className="text-xs text-faint">{hint}</p>
                  </div>
                </div>
              ))}
            </div>
            <div className="flex items-center gap-3">
              <Switch
                aria-label="Fail-fast review"
                checked={draft.review.fail_fast ?? false}
                onChange={(checked) => update({ review: { ...draft.review, fail_fast: checked } })}
              />
              <div>
                <p className="text-sm font-medium">Fail-fast review</p>
                <p className="text-xs text-faint">
                  End a review round on its first changes-requested verdict and cancel the seats still reviewing
                </p>
              </div>
            </div>
            <div className="flex items-center gap-3">
              <Switch
                aria-label="Distinct seat models"
                checked={draft.review.distinct_models ?? false}
                onChange={(checked) => {
                  // Off omits the key, matching the fetched document, so the draft reads as unchanged.
                  const { distinct_models: _off, ...review } = draft.review
                  update({ review: checked ? { ...review, distinct_models: true } : review })
                }}
              />
              <div>
                <p className="text-sm font-medium">Distinct seat models</p>
                <p className="text-xs text-faint">
                  Refuse a review seat claim that repeats the name another seat of the round reports. Names are
                  self-reported and never verified. New tasks only.
                </p>
              </div>
            </div>
          </div>
          <div className="grid gap-3 sm:grid-cols-2">
            <Field
              label="Review rounds before check-in"
              hint="Unsupervised implement-review rounds before the task pauses for an operator."
            >
              <Input
                type="number"
                min={1}
                value={draft.max_bounces}
                onChange={(event) => update({ max_bounces: Number(event.target.value) })}
              />
            </Field>
            <Field label="Review seats" hint="Independent verdicts required in each review round.">
              <Input
                aria-label="Review seats"
                type="number"
                min={1}
                value={seatCount}
                onChange={(event) => {
                  const count = Math.max(1, Number(event.target.value) || 1)
                  update({ review: { ...draft.review, seats: Array.from({ length: count }, () => ({})) } })
                }}
              />
            </Field>
            <ReviewScopeSetting
              label="Later review rounds"
              value={laterRoundReview}
              options={laterRoundReviewOptions}
              hints={laterRoundReviewHints}
              errors={errors.filter((error) => error.field === 'later_round_review')}
              onChange={(value) => update({ later_round_review: value })}
            />
            <ReviewScopeSetting
              label="Refresh review"
              value={refreshReview}
              options={refreshReviewOptions}
              hints={refreshReviewHints}
              errors={errors.filter((error) => error.field === 'refresh_review')}
              onChange={(value) => update({ refresh_review: value })}
            />
            <div className="space-y-2 border-t border-line pt-3">
              <label className="flex items-center gap-2 text-xs font-medium text-ink">
                <input
                  type="checkbox"
                  checked={draft.advisory_polish_skip_review ?? false}
                  onChange={(event) => update({ advisory_polish_skip_review: event.target.checked })}
                />
                Skip re-review on advisory-only polish
              </label>
              <p className="text-xs text-faint">
                When enabled, an approved round with only P3/P4 findings offers one bounded polish pass that can close
                without a new review round.
              </p>
              <Field label="Advisory polish line cap">
                <Input
                  aria-label="Advisory polish line cap"
                  type="number"
                  min={1}
                  value={draft.advisory_polish_max_lines ?? 200}
                  onChange={(event) => {
                    const parsed = Number.parseInt(event.target.value, 10)
                    update({ advisory_polish_max_lines: Number.isFinite(parsed) ? parsed : 200 })
                  }}
                />
              </Field>
            </div>
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader className="flex-wrap">
          <CardTitle>Stage timeouts</CardTitle>
          <span className="text-xs text-faint">Each value is a positive duration such as 30m or 4h.</span>
        </CardHeader>
        <CardContent className="grid gap-3 md:grid-cols-3">
          <Field label="Plan">
            <Input
              aria-label="Plan stage timeout"
              value={draft.stage_timeouts.spec}
              onChange={(event) => updateStageTimeout('spec', event.target.value)}
            />
          </Field>
          <Field label="Implementation">
            <Input
              aria-label="Implementation stage timeout"
              value={draft.stage_timeouts.implement}
              onChange={(event) => updateStageTimeout('implement', event.target.value)}
            />
          </Field>
          <Field label="Review">
            <Input
              aria-label="Review stage timeout"
              value={draft.stage_timeouts.review}
              onChange={(event) => updateStageTimeout('review', event.target.value)}
            />
          </Field>
        </CardContent>
      </Card>

      <ProgressReportCard
        value={draft.execution.progress_report_interval ?? ''}
        errors={errors.filter((error) => error.field === 'execution.progress_report_interval')}
        onChange={(value) => update({ execution: { ...draft.execution, progress_report_interval: value } })}
      />

      <RiskPolicyCard
        draft={draft}
        setDraft={setDraft}
        errors={errors.filter((error) => error.field.startsWith('risk_policy'))}
        // A warning describes the saved policy, so an unsaved edit hides it
        // until the next save answers again.
        warnings={riskChanged ? [] : warnings.filter((warning) => warning.field === 'risk_policy')}
      />
    </div>
  )
}

// The progress report interval is live workspace policy: the next work order
// read states it, and no task freezes it. The field shows the value the
// configuration read serves and sends the text as typed. The server judges
// it, and a refusal shows here (component-web-dashboard invariant 33;
// req-delegated-execution AC-6.4).
function ProgressReportCard({
  value,
  errors,
  onChange,
}: {
  value: string
  errors: Array<{ field: string; message: string }>
  onChange: (value: string) => void
}) {
  const hintId = useId()
  return (
    <Card>
      <CardHeader className="flex-wrap">
        <CardTitle>Progress reports</CardTitle>
        <span className="text-xs text-faint">A change applies at the next work order read. No task freezes it.</span>
      </CardHeader>
      <CardContent className="grid gap-3 md:grid-cols-3">
        <div>
          <Field label="Progress report interval">
            <Input
              aria-label="Progress report interval"
              aria-describedby={hintId}
              aria-invalid={errors.length > 0 || undefined}
              value={value}
              onChange={(event) => onChange(event.target.value)}
            />
          </Field>
          <p id={hintId} className="mt-1 text-xs text-faint">
            A session that holds a claim reports progress at least this often. Use a duration from 1m to 60m. Use 0 to
            turn the interval off.
          </p>
          {errors.map((error) => (
            <p key={error.field + error.message} role="alert" className="mt-1 text-xs text-failure">
              {error.message}
            </p>
          ))}
        </div>
      </CardContent>
    </Card>
  )
}

const laterRoundReviewOptions: Array<{ value: LaterRoundReview; label: string }> = [
  { value: 'full', label: 'Whole change' },
  { value: 'delta', label: 'Changes since the last complete round' },
]

const laterRoundReviewHints: Record<LaterRoundReview, string> = {
  full: 'Post-bounce: a review round after changes are requested reviews the whole change. New tasks only.',
  delta:
    'Post-bounce: a review round after changes are requested reviews only the changes since the last complete round. New tasks only.',
}

const refreshReviewOptions: Array<{ value: WorkspaceRefreshReview; label: string }> = [
  { value: 'delta', label: 'Changes since the approved commit' },
  { value: 'full', label: 'Whole change' },
]

const refreshReviewHints: Record<WorkspaceRefreshReview, string> = {
  delta:
    'Post-approval head move: when the branch changes after approval, the refresh review covers only the changes since the approved commit. New tasks only.',
  full: 'Post-approval head move: when the branch changes after approval, the refresh review covers the whole change. New tasks only.',
}

// One review scope setting: a select, the sentence that says what the chosen
// value does, and the save refusals that name the member
// (feature-delta-review-rounds DR-1).
function ReviewScopeSetting<T extends string>({
  label,
  value,
  options,
  hints,
  errors,
  onChange,
}: {
  label: string
  value: T
  options: Array<{ value: T; label: string }>
  hints: Record<T, string>
  errors: Array<{ field: string; message: string }>
  onChange: (value: T) => void
}) {
  const hintId = useId()
  return (
    <div className="sm:col-span-2">
      <Field label={label}>
        <Select
          aria-label={label}
          aria-describedby={hintId}
          value={value}
          onChange={(event) => onChange(event.target.value as T)}
        >
          {options.map((option) => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </Select>
      </Field>
      <p id={hintId} className="mt-1 text-xs text-faint">
        {hints[value]}
      </p>
      {errors.map((error) => (
        <p key={error.field + error.message} role="alert" className="mt-1 text-xs text-failure">
          {error.message}
        </p>
      ))}
    </div>
  )
}

const riskModes: Array<{ value: RiskMode; label: string }> = [
  { value: 'off', label: 'Off' },
  { value: 'record', label: 'Record' },
  { value: 'enforce', label: 'Enforce' },
]

const riskTiers: Array<{ value: RiskTier; label: string }> = [
  { value: 'low', label: 'Low' },
  { value: 'medium', label: 'Medium' },
  { value: 'high', label: 'High' },
]

// The table a policy turned on without a stated table uses
// (req-risk-based-review AC-1.3).
const defaultRiskTiers: RiskTierTable = {
  low: { agent_reviews: 1, human_approvals: 0 },
  medium: { agent_reviews: 1, human_approvals: 1 },
  high: { agent_reviews: 2, human_approvals: 2 },
}

const riskModeHints: Record<RiskMode, string> = {
  off: 'No task gets a risk tier.',
  record: 'Each new task gets a risk tier. Reviews, approvals, and merges do not change.',
  enforce: 'Each new task gets a risk tier, and its tier sets the reviews and approvals it needs.',
}

// The workspace risk policy (req-risk-based-review REQ-1). A workspace with no
// policy reads as Off, and the draft keeps the key absent until an operator
// chooses a mode, so an unrelated save does not write it.
function RiskPolicyCard({
  draft,
  setDraft,
  errors,
  warnings,
}: {
  draft: WorkspaceConfigDocument
  setDraft: (value: WorkspaceConfigDocument) => void
  errors: Array<{ field: string; message: string }>
  warnings: ConfigWarning[]
}) {
  const policy = draft.risk_policy
  const mode: RiskMode = policy?.mode ?? 'off'
  const tiers = policy?.tiers ?? defaultRiskTiers
  const setMode = (next: RiskMode) => {
    if (!policy && next === 'off') return
    setDraft({ ...draft, risk_policy: { mode: next, tiers: structuredClone(tiers) } })
  }
  const setCount = (tier: RiskTier, key: 'agent_reviews' | 'human_approvals', value: string) => {
    setDraft({
      ...draft,
      risk_policy: { mode, tiers: { ...tiers, [tier]: { ...tiers[tier], [key]: Number(value) } } },
    })
  }
  return (
    <Card>
      <CardHeader className="flex-wrap">
        <CardTitle>Risk review</CardTitle>
        <span className="text-xs text-faint">Frozen onto each task at intake. Existing tasks keep theirs.</span>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="max-w-xs">
          <Field label="Risk mode">
            <Select aria-label="Risk mode" value={mode} onChange={(event) => setMode(event.target.value as RiskMode)}>
              {riskModes.map((entry) => (
                <option key={entry.value} value={entry.value}>
                  {entry.label}
                </option>
              ))}
            </Select>
          </Field>
          <p className="mt-1 text-xs text-faint">{riskModeHints[mode]}</p>
        </div>
        {mode !== 'off' && (
          <div className="space-y-2">
            <p className="text-xs text-faint">
              Each tier needs at least one agent review. No number can be lower than the same number in the tier below.
            </p>
            <table className="w-full max-w-lg text-sm" aria-label="Risk tier requirements">
              <thead>
                <tr className="text-left text-xs text-muted">
                  <th scope="col" className="py-1 pr-3 font-medium">
                    Tier
                  </th>
                  <th scope="col" className="py-1 pr-3 font-medium">
                    Agent reviews
                  </th>
                  <th scope="col" className="py-1 font-medium">
                    Human approvals
                  </th>
                </tr>
              </thead>
              <tbody>
                {riskTiers.map((tier) => (
                  <tr key={tier.value} className="border-t border-border">
                    <th scope="row" className="py-2 pr-3 text-left font-medium">
                      {tier.label}
                    </th>
                    <td className="py-2 pr-3">
                      <Input
                        aria-label={`${tier.label} agent reviews`}
                        type="number"
                        min={1}
                        step={1}
                        className="max-w-24"
                        value={tiers[tier.value].agent_reviews}
                        onChange={(event) => setCount(tier.value, 'agent_reviews', event.target.value)}
                      />
                    </td>
                    <td className="py-2">
                      <Input
                        aria-label={`${tier.label} human approvals`}
                        type="number"
                        min={0}
                        step={1}
                        className="max-w-24"
                        value={tiers[tier.value].human_approvals}
                        onChange={(event) => setCount(tier.value, 'human_approvals', event.target.value)}
                      />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {errors.map((error) => (
          <p key={error.field + error.message} role="alert" className="text-xs text-failure">
            {error.message}
          </p>
        ))}
        {warnings.map((warning) => (
          <p
            key={warning.code}
            role="status"
            className="rounded-md border border-attention/30 bg-attention-soft p-2 text-xs text-attention"
          >
            {warning.message}
          </p>
        ))}
      </CardContent>
    </Card>
  )
}
function ReadOnly({
  snapshot,
  configuration,
  refreshFailed,
  onRefresh,
}: {
  snapshot: NonNullable<ReturnType<typeof useWorkspace>['data']>
  configuration?: WorkspaceConfigDocument
  refreshFailed: boolean
  onRefresh: () => void
}) {
  const { workspace } = useWorkspaceSelection()
  return (
    <div className="mt-6 space-y-4">
      <Card>
        <CardHeader>
          <CardTitle>{snapshot.workspace}</CardTitle>
        </CardHeader>
        <CardContent>
          <p className="text-sm text-muted">
            {snapshot.repos?.length ?? 0} repositories · {snapshot.database} · check-in after {snapshot.max_bounces}{' '}
            review rounds ·{' '}
            {snapshot.recovery?.automatic_recoveries === 0
              ? 'off'
              : `${snapshot.recovery?.automatic_recoveries ?? 2} automatic recoveries`}{' '}
            / {snapshot.recovery?.window ?? '24h'}
          </p>
          {/* view_workspace serves the configuration, so every member sees the
              setting it governs (req-delivery-and-forge AC-8.5). */}
          {configuration && (
            <p className="mt-2 text-sm text-muted">
              GitHub issue publication for approved plans:{' '}
              <span className="font-medium text-foreground">
                {configuration.issue_publication?.enabled ? 'on' : 'off'}
              </span>
            </p>
          )}
          {configuration && (
            <p className="mt-2 text-sm text-muted">
              Risk mode: <span className="font-medium text-foreground">{configuration.risk_policy?.mode ?? 'off'}</span>
            </p>
          )}
          {configuration && (
            <p className="mt-2 text-sm text-muted">
              Automatic crate branches:{' '}
              <span className="font-medium text-foreground">{configuration.auto_crate_branch ? 'on' : 'off'}</span>
            </p>
          )}
          {/* Every member sees each repository's install task, with no install
              control (req-repository-onboarding AC-3.7). */}
          {refreshFailed && (
            <div className="mt-2">
              <RefreshFailed
                message="Conveyor could not read the configuration again. This page shows the last configuration it read."
                onRefresh={onRefresh}
              />
            </div>
          )}
          {(configuration?.repos ?? []).length > 0 && (
            <ul className="mt-3 space-y-2" aria-label="Repositories">
              {(configuration?.repos ?? []).map((repo) => (
                <li key={repo.name} className="flex flex-wrap items-center gap-2 text-sm">
                  <span className="font-mono">{repo.name}</span>
                  {repo.install_task && <InstallTaskLink workspace={workspace} task={repo.install_task} />}
                </li>
              ))}
            </ul>
          )}
        </CardContent>
      </Card>
    </div>
  )
}
