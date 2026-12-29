import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useId, useState } from 'react'
import {
  type DecisionMode,
  type DecisionModeLevel,
  type DecisionModeSetting,
  fetchDecisionMode,
  saveDecisionMode,
} from '../../lib/api'
import { decisionModeQueryKey, decisionModesQueryKey } from '../../lib/query-keys'
import { cn } from '../../lib/utils'
import { useWorkspaceCapability } from '../app-shell'
import { Button } from '../ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'
import { Skeleton } from '../ui/skeleton'

const modes: { value: DecisionMode; label: string; text: string }[] = [
  { value: 'ask', label: 'Ask', text: 'A person confirms every decision.' },
  {
    value: 'auto',
    label: 'Auto',
    text: 'Conveyor can make routine engineering decisions. A person confirms each architecture decision.',
  },
  {
    value: 'product_only',
    label: 'Product-only',
    text: 'Conveyor can make every engineering decision. A person still decides about the product, cost, data access, and acts that nobody can undo.',
  },
]

const inheritLabel = { crate: 'Use the workspace mode', task: 'Use the mode of its crate or workspace' }

function sourceText(level: DecisionModeLevel, source: DecisionModeSetting['source']) {
  if (source === 'default') return 'Nobody set a mode, so the default applies.'
  if (source === level) return `Set on this ${level}.`
  return source === 'crate' ? 'Set on the crate of this task.' : 'Set on the workspace.'
}

// What the mode changes for approvals: only those that a new task starts with.
function effectText(level: DecisionModeLevel, { task_defaults: defaults }: DecisionModeSetting) {
  if (level === 'task')
    return 'This task keeps the plan and merge approvals it was created with. A mode change does not add or remove one.'
  if (!defaults) return 'The mode sets which approvals a new task starts with. Existing tasks keep theirs.'
  const plan = defaults.plan_state === 'needed'
  const merge = defaults.merge_approval
  const start =
    plan && merge
      ? 'New tasks here wait for a person to approve the plan and the merge.'
      : plan
        ? 'New tasks here wait for a person to approve the plan, but not the merge.'
        : merge
          ? 'New tasks here need no plan. They wait for a person to approve the merge.'
          : 'New tasks here need no plan, and no person has to approve the merge.'
  return `${start} Existing tasks keep their approvals. The risk policy can still require people to approve a merge.`
}

type Props = { workspace: string; level: DecisionModeLevel; id: string }

/**
 * The decision mode of one workspace, crate, or task. Everyone who can open the
 * page sees the mode that applies and where it comes from, exactly as the server
 * resolved it. A person who can confirm decisions can change it.
 */
export function DecisionModeSection(props: Props) {
  // A choice that nobody saved never moves to another record.
  return <DecisionModeCard key={`${props.workspace}/${props.level}/${props.id}`} {...props} />
}

function DecisionModeCard({ workspace, level, id }: Props) {
  const titleId = useId()
  const [editing, setEditing] = useState(false)
  const canEdit = useWorkspaceCapability('confirm_documents')
  const read = useQuery({
    queryKey: decisionModeQueryKey(workspace, level, id),
    queryFn: ({ signal }) => fetchDecisionMode(workspace, level, id, signal),
    enabled: Boolean(workspace && id),
  })
  const effective = read.data && modes.find((mode) => mode.value === read.data.effective_mode)
  return (
    <Card>
      <section aria-labelledby={titleId} data-decision-mode={level}>
        <CardHeader className="items-center">
          <CardTitle id={titleId}>Decision mode</CardTitle>
          {canEdit && read.data && !editing && (
            <Button size="sm" variant="ghost" onClick={() => setEditing(true)}>
              Change
            </Button>
          )}
        </CardHeader>
        <CardContent className="space-y-3">
          {read.isPending && <Skeleton className="h-10" />}
          {!read.data && read.isError && (
            <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-muted">
              <p>The decision mode did not load.</p>
              <Button size="sm" variant="outline" disabled={read.isFetching} onClick={() => void read.refetch()}>
                Try again
              </Button>
            </div>
          )}
          {read.data && (
            <>
              <div className="text-sm" data-effective-mode={read.data.effective_mode}>
                <p className="font-medium text-foreground">{effective?.label ?? read.data.effective_mode}</p>
                <p className="text-muted">{sourceText(level, read.data.source)}</p>
                {!(canEdit && editing) && effective && (
                  <p className="mt-1 text-xs leading-5 text-muted">{effective.text}</p>
                )}
              </div>
              <p className="text-xs leading-5 text-muted">
                Agents can record choices within this mode. Each one waits for review and takes effect on merge.
              </p>
              <p className="text-xs leading-5 text-muted">{effectText(level, read.data)}</p>
              {canEdit && editing && (
                <p className="text-xs leading-5 text-muted">
                  When you allow less, you must adopt or dismiss each waiting choice that goes beyond the new mode.
                </p>
              )}
              {canEdit && editing && (
                <DecisionModeForm
                  workspace={workspace}
                  level={level}
                  id={id}
                  setting={read.data}
                  onClose={() => setEditing(false)}
                />
              )}
            </>
          )}
        </CardContent>
      </section>
    </Card>
  )
}

function DecisionModeForm({
  workspace,
  level,
  id,
  setting,
  onClose,
}: Props & { setting: DecisionModeSetting; onClose: () => void }) {
  const name = useId()
  const queryClient = useQueryClient()
  // undefined follows the saved choice, so another person's change shows here.
  const [choice, setChoice] = useState<DecisionMode | null | undefined>(undefined)
  const save = useMutation({
    mutationFn: (mode: DecisionMode | null) => saveDecisionMode(workspace, level, id, mode),
    onSuccess: async (saved) => {
      const queryKey = decisionModeQueryKey(workspace, level, id)
      // A read that started before the save can hold the earlier mode.
      await queryClient.cancelQueries({ queryKey })
      queryClient.setQueryData(queryKey, saved)
      onClose()
      // Every crate and task below this level can follow it.
      void queryClient.invalidateQueries({ queryKey: decisionModesQueryKey(workspace) })
    },
  })
  const selected = choice === undefined ? setting.mode : choice
  const unset = level === 'workspace' && selected === null
  const options: { value: DecisionMode | null; label: string; text?: string }[] =
    level === 'workspace' ? modes : [{ value: null, label: inheritLabel[level] }, ...modes]
  const changed = selected !== setting.mode
  return (
    <form
      className="space-y-3 border-t border-border pt-3"
      onSubmit={(event) => {
        event.preventDefault()
        if (changed && !save.isPending) save.mutate(selected)
      }}
    >
      <fieldset disabled={save.isPending} className="m-0 min-w-0 space-y-1 border-0 p-0">
        <legend className="mb-1 text-xs font-medium text-muted">Mode for this {level}</legend>
        {options.map((option) => {
          // A workspace that has no choice of its own runs as Ask.
          const checked = unset ? option.value === 'ask' : option.value === selected
          return (
            <label
              key={option.value ?? 'inherit'}
              className={cn(
                'flex min-h-10 cursor-pointer items-start gap-2.5 rounded-md px-2 py-2 hover:bg-surface',
                checked && 'bg-surface',
              )}
            >
              <input
                type="radio"
                name={name}
                checked={checked}
                onChange={() => {
                  save.reset()
                  setChoice(option.value)
                }}
                className="mt-1 shrink-0 accent-primary"
              />
              <span className="min-w-0">
                <span className="block text-sm font-medium text-foreground">{option.label}</span>
                {option.text && <span className="block text-xs leading-5 text-muted">{option.text}</span>}
              </span>
            </label>
          )
        })}
      </fieldset>
      {save.error != null && (
        <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
          Conveyor did not confirm the change. {save.error.message}
        </p>
      )}
      <div className="flex gap-2">
        <Button type="submit" size="sm" disabled={!changed || save.isPending}>
          {save.isPending ? 'Saving' : 'Save mode'}
        </Button>
        <Button type="button" size="sm" variant="ghost" disabled={save.isPending} onClick={onClose}>
          Cancel
        </Button>
      </div>
    </form>
  )
}
