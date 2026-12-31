import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useId } from 'react'
import { EnvironmentRequestError, setEnvironmentAutoFix } from '../../lib/api'
import { errorSentence } from '../../lib/errors'
import type { EnvironmentRecord } from '../../lib/types'
import { Switch } from '../ui/switch'

/**
 * Whether Conveyor files fix tasks for this environment by itself. The switch
 * always shows what the server served. It never moves first: it waits for the
 * answer and for the next read, so a refusal leaves the true value on screen. An
 * archived environment keeps its value and offers no change.
 */
export function AutoFixControl({
  workspace,
  environment,
  canManage,
}: {
  workspace: string
  environment: EnvironmentRecord
  canManage: boolean
}) {
  const queryClient = useQueryClient()
  const helpId = useId()
  const enabled = environment.auto_fix_enabled === true
  const save = useMutation({
    // An offline browser fails at once. A paused change would be sent later
    // without the person.
    networkMode: 'always',
    mutationFn: (next: boolean) => setEnvironmentAutoFix(workspace, environment.id, next),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ['environments', workspace] }),
  })
  const refused = save.error instanceof EnvironmentRequestError && save.error.status < 500
  return (
    <div data-auto-fix={enabled ? 'on' : 'off'} className="space-y-1">
      <div className="flex items-center gap-2">
        {canManage && !environment.archived && (
          <Switch
            checked={enabled}
            disabled={save.isPending}
            aria-label={`Automatic fixes for ${environment.name}`}
            aria-describedby={helpId}
            onChange={(next) => save.mutate(next)}
          />
        )}
        <span>{save.isPending ? 'Saving…' : enabled ? 'On' : 'Off'}</span>
      </div>
      <p id={helpId} className="text-xs text-muted">
        {environment.archived
          ? 'Conveyor files no fix tasks while this environment is archived.'
          : enabled
            ? 'Conveyor files a fix task for each new or returning error that a watcher reports. A person approves each merge.'
            : 'Conveyor files no fix tasks by itself.'}
      </p>
      {save.error && (
        <p role="alert" className="text-xs text-failure">
          {refused
            ? `${errorSentence(save.error)} Nothing changed.`
            : 'No answer arrived. The page read the setting again and shows what Conveyor has now.'}
        </p>
      )}
    </div>
  )
}
