import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Building2 } from 'lucide-react'
import { useEffect, useId, useState } from 'react'
import { createWorkspaceGitHubAppManifest, disconnectWorkspaceGitHubApp, fetchWorkspaceGitHubApp } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { DeploymentReportsState, WorkspaceGitHubAppStatus } from '../../lib/types'
import { fullTime } from '../../lib/utils'
import { useWorkspaceCapability, useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { Badge } from '../ui/badge'
import { Dialog } from '../ui/dialog'
import { Input } from '../ui/input'
import { SettingsRow, SummaryLine } from './settings-row'
import { WorkspaceGitHubWebhookPanel } from './workspace-github-webhook-panel'

export function WorkspaceGitHubAppCard() {
  const organizationID = useId()
  const canManage = useWorkspaceCapability('manage_workspace')
  const { workspace } = useWorkspaceSelection()
  const queryClient = useQueryClient()
  const [organization, setOrganization] = useState('')
  const [confirmDisconnect, setConfirmDisconnect] = useState(false)
  const queryKey = ['workspace-github-app', workspace]
  const status = useQuery({
    queryKey,
    queryFn: () => fetchWorkspaceGitHubApp(workspace),
    enabled: canManage && Boolean(workspace),
    retry: false,
    staleTime: 0,
    refetchOnMount: 'always',
  })
  const { refetch } = status
  useEffect(() => {
    if (!canManage || !workspace) return
    // Refresh even when the browser restores settings from its back/forward cache.
    const refresh = () => void refetch()
    window.addEventListener('pageshow', refresh)
    return () => window.removeEventListener('pageshow', refresh)
  }, [canManage, workspace, refetch])
  const connect = useMutation({
    mutationFn: async (org: string) => {
      const response = await createWorkspaceGitHubAppManifest(workspace)
      // DEC-59: send the public manifest directly to GitHub, never to a query cache or storage.
      const target = org
        ? `https://github.com/organizations/${encodeURIComponent(org)}/settings/apps/new`
        : 'https://github.com/settings/apps/new'
      const form = document.createElement('form')
      form.method = 'POST'
      form.action = `${target}?state=${encodeURIComponent(response.state)}`
      form.target = '_top'
      form.hidden = true
      const manifest = document.createElement('input')
      manifest.type = 'hidden'
      manifest.name = 'manifest'
      manifest.value = JSON.stringify(response.manifest)
      form.append(manifest)
      document.body.append(form)
      try {
        form.submit()
      } finally {
        form.remove()
      }
    },
  })
  const disconnect = useMutation({
    mutationFn: () => disconnectWorkspaceGitHubApp(workspace),
    onSuccess: async () => {
      setConfirmDisconnect(false)
      await queryClient.invalidateQueries({ queryKey })
    },
  })
  if (!canManage || !workspace) return null
  const current = status.data
  const pending = connect.isPending || disconnect.isPending
  const closeDialog = () => {
    if (!disconnect.isPending) setConfirmDisconnect(false)
  }
  // The closed row states facts only from a read that is current: while a
  // read is in flight or after it failed, it says so and never repeats the
  // cached status (component-web-dashboard invariant 27).
  const reading = status.isPending || status.isFetching
  const shown = !reading && status.isSuccess ? status.data : undefined
  const needsAttention =
    shown !== undefined &&
    (!shown.connected || shown.repositories.some((repository) => !repository.covered) || !shown.webhook?.configured)
  const summary = reading ? (
    <SummaryLine>Reading the GitHub connection…</SummaryLine>
  ) : status.isError ? (
    <SummaryLine>Conveyor could not read the GitHub connection.</SummaryLine>
  ) : shown ? (
    <GitHubAppSummary status={shown} />
  ) : null

  return (
    <SettingsRow
      icon={Building2}
      title="GitHub App"
      action="Manage"
      summary={summary}
      badge={needsAttention ? <Badge variant="attention">Needs attention</Badge> : undefined}
    >
      <div className="space-y-4">
        {status.isPending && <p className="text-sm text-muted">Loading GitHub connection…</p>}
        {status.error && (
          <p className="text-sm text-failure" role="alert">
            {errorMessage(status.error)}
          </p>
        )}
        {status.isSuccess && !current?.connected && (
          <>
            <p className="text-sm leading-6 text-muted">
              Conveyor needs its own GitHub identity for this workspace. Connect an app and choose the repositories it
              can access.
            </p>
            <form
              className="flex flex-wrap items-end gap-2"
              aria-label="Connect GitHub"
              onSubmit={(event) => {
                event.preventDefault()
                connect.mutate(organization.trim())
              }}
            >
              <label htmlFor={organizationID} className="space-y-1 text-sm">
                <span>Organization (optional)</span>
                <Input
                  id={organizationID}
                  value={organization}
                  onChange={(event) => setOrganization(event.target.value)}
                  disabled={pending}
                  autoComplete="off"
                  placeholder="Organization name"
                />
              </label>
              <Button type="submit" disabled={pending}>
                {connect.isPending ? 'Connecting…' : 'Connect GitHub'}
              </Button>
            </form>
          </>
        )}
        {current?.connected && (
          <>
            <div>
              <p className="text-sm font-medium">{current.app_slug}</p>
              <p className="text-sm text-muted">{installationText(current) ?? 'Not installed yet.'}</p>
            </div>
            <ul className="space-y-2" aria-label="Repository coverage">
              {current.repositories.map((repository) => (
                <li
                  key={repository.name}
                  className="flex flex-wrap items-center gap-2 rounded-md border border-border p-3 text-sm"
                >
                  <span className="font-medium">{repository.name}</span>
                  <span className={repository.covered ? 'text-positive' : 'text-attention'}>
                    {repository.covered ? 'Covered' : 'Not covered'}
                  </span>
                  {!repository.covered && current.installation_url && (
                    <a className="text-primary underline" href={current.installation_url}>
                      Install on GitHub
                    </a>
                  )}
                </li>
              ))}
            </ul>
            {current.repositories.length === 0 && <p className="text-sm text-muted">No repositories registered.</p>}
            {current.deployment_reports && <DeploymentReports state={current.deployment_reports} />}
            <div className="flex items-center gap-3">
              <a
                className="text-sm text-primary underline"
                href={
                  current.installation_url ??
                  `https://github.com/apps/${encodeURIComponent(current.app_slug)}/installations/new`
                }
              >
                Manage on GitHub
              </a>
              <Button
                type="button"
                variant="destructive"
                disabled={pending}
                onClick={() => {
                  disconnect.reset()
                  setConfirmDisconnect(true)
                }}
              >
                Disconnect
              </Button>
            </div>
            {current.webhook && (
              <WorkspaceGitHubWebhookPanel
                workspace={workspace}
                appSlug={current.app_slug}
                installationAccount={current.installation_account}
                webhook={current.webhook}
                onSecretGenerated={() => void queryClient.invalidateQueries({ queryKey })}
              />
            )}
          </>
        )}
        {connect.error && (
          <p className="text-sm text-failure" role="alert">
            {errorMessage(connect.error)}
          </p>
        )}
      </div>
      {confirmDisconnect && (
        <Dialog label="Disconnect GitHub App" onClose={closeDialog}>
          <div className="space-y-4 p-5">
            <h2 className="text-base font-semibold">Disconnect GitHub App?</h2>
            <p className="text-sm leading-6 text-muted">
              Conveyor will lose access to this workspace’s GitHub repositories. You can connect an app again later.
            </p>
            {disconnect.error && (
              <p className="text-sm text-failure" role="alert">
                {errorMessage(disconnect.error)}
              </p>
            )}
            <div className="flex justify-end gap-2">
              <Button type="button" variant="outline" disabled={pending} onClick={closeDialog}>
                Cancel
              </Button>
              <Button type="button" variant="destructive" disabled={pending} onClick={() => disconnect.mutate()}>
                {disconnect.isPending ? 'Disconnecting…' : 'Disconnect'}
              </Button>
            </div>
          </div>
        </Dialog>
      )}
    </SettingsRow>
  )
}

// GitHub can leave an installation without an account name. The read serves
// `deployment_reports` for every installation, so its presence tells such an
// installation from an App that is not installed.
function installationText(status: WorkspaceGitHubAppStatus) {
  if (status.installation_account) return `Installed on ${status.installation_account}`
  return status.deployment_reports ? 'Installed. Account name not available.' : undefined
}

// The connection facts of the closed row (req-delivery-and-forge AC-1.5;
// req-quiet-idle-runtime AC-3.6).
function GitHubAppSummary({ status }: { status: WorkspaceGitHubAppStatus }) {
  if (!status.connected) return <SummaryLine>No GitHub App is connected.</SummaryLine>
  const webhook = status.webhook
  return (
    <>
      <SummaryLine>
        <span className="text-foreground">{status.app_slug}</span>
        {' · '}
        {installationText(status) ?? 'Not installed yet'}
      </SummaryLine>
      {status.repositories.length === 0 && <SummaryLine>No repositories registered.</SummaryLine>}
      {status.repositories.map((repository) => (
        <SummaryLine key={repository.name}>
          {repository.name}:{' '}
          <span className={repository.covered ? 'text-positive' : 'text-attention'}>
            {repository.covered ? 'covered' : 'not covered'}
          </span>
        </SummaryLine>
      ))}
      <SummaryLine className={webhook?.configured ? undefined : 'text-attention'}>
        {webhook?.configured ? 'Webhook delivery configured' : 'Webhook delivery not configured'}
      </SummaryLine>
      <SummaryLine>
        {webhook?.last_delivery_at
          ? `Last delivery accepted ${fullTime(webhook.last_delivery_at)}`
          : 'No delivery has arrived yet'}
      </SummaryLine>
    </>
  )
}

// What the installation lacks for GitHub to send deployment reports, from the
// served `deployment_reports` (component-production-feedback invariant 12;
// DEC-149(5)). The read omits the field when the App has no installation, and
// then this line does not render.
const deploymentReportsMissing: Record<
  Exclude<DeploymentReportsState, 'on' | 'event_unknown'>,
  { missing: string; add: string }
> = {
  missing_permission: {
    missing: 'The App does not have read access to Deployments.',
    add: 'The App owner must give the App read access to Deployments on GitHub.',
  },
  missing_event: {
    missing: 'The App does not subscribe to the Deployment status event.',
    add: 'The App owner must subscribe the App to the Deployment status event on GitHub.',
  },
  missing_permission_and_event: {
    missing: 'The App does not have read access to Deployments and does not subscribe to the Deployment status event.',
    add: 'The App owner must give the App read access to Deployments and subscribe it to the Deployment status event on GitHub.',
  },
}

function DeploymentReports({ state }: { state: DeploymentReportsState }) {
  if (state === 'on')
    return (
      <p className="text-sm" data-deployment-reports={state}>
        <span className="font-medium">Deployment reports:</span> <span className="text-positive">on</span>. GitHub sends
        deployment reports to Conveyor.
      </p>
    )
  // Nothing is known to be missing, so this state gives no repair advice.
  if (state === 'event_unknown')
    return (
      <p className="text-sm" data-deployment-reports={state}>
        <span className="font-medium">Deployment reports:</span> not confirmed. The App has read access to Deployments.
        Conveyor has not yet seen which events this installation sends.
      </p>
    )
  const text = deploymentReportsMissing[state]
  if (!text) return null
  return (
    <div
      className="space-y-1 rounded-md border border-attention/30 bg-attention-soft p-3 text-sm"
      data-deployment-reports={state}
    >
      <p>
        <span className="font-medium">Deployment reports:</span> <span className="text-attention">off</span>.{' '}
        {text.missing}
      </p>
      <p className="text-muted">
        {text.add} Then an owner of the installation account must approve the change to the installation.
      </p>
    </div>
  )
}
