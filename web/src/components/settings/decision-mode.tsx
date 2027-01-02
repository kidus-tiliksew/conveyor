import { type UseQueryResult, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown } from 'lucide-react'
import { useEffect, useId, useState } from 'react'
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
import { ChoiceSegments } from '../workspace/policy-tab'

const modes: { value: DecisionMode; label: string }[] = [
  { value: 'ask', label: 'Ask' },
  { value: 'auto', label: 'Auto' },
  { value: 'product_only', label: 'Product-only' },
]

const modeLabel = (mode: DecisionMode) => modes.find((entry) => entry.value === mode)?.label ?? mode

// How much each mode lets Conveyor decide, to tell when a new choice allows less.
const reach: Record<DecisionMode, number> = { ask: 0, auto: 1, product_only: 2 }

// Who decides each kind of choice. The last row stays with a person in every mode.
function facts(mode: DecisionMode): [string, boolean][] {
  return [
    ['Routine engineering', mode !== 'ask'],
    ['Architecture', mode === 'product_only'],
    ['Product, cost, data access, acts nobody can undo', false],
  ]
}

function sourceText(level: DecisionModeLevel, source: DecisionModeSetting['source']) {
  if (source === 'default') return 'Default'
  if (source === level) return 'Set here'
  return source === 'crate' ? 'From the crate' : 'From the workspace'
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

function DecisionModeCard(props: Props) {
  const { workspace, level, id } = props
  const read = useQuery({
    queryKey: decisionModeQueryKey(workspace, level, id),
    queryFn: ({ signal }) => fetchDecisionMode(workspace, level, id, signal),
    enabled: Boolean(workspace && id),
  })
  return level === 'workspace' ? <WorkspaceMode {...props} read={read} /> : <ModeLine {...props} read={read} />
}

type Read = UseQueryResult<DecisionModeSetting>

function ReadState({ read }: { read: Read }) {
  if (read.isPending) return <Skeleton className="h-8 w-full" />
  if (read.data || !read.isError) return null
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 text-sm text-muted">
      <p>The decision mode did not load.</p>
      <Button size="sm" variant="outline" disabled={read.isFetching} onClick={() => void read.refetch()}>
        Try again
      </Button>
    </div>
  )
}

// The choice a person is making and its save. Nothing saves before "Save mode",
// and the save never goes through the workspace draft. Without the permission
// to confirm decisions, or while its read fails, there is no choice at all: the
// card shows only the effective mode, and an unsaved choice is dropped.
function useModeChoice({ workspace, level, id }: Props, setting: DecisionModeSetting | undefined, canEdit: boolean) {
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
      setChoice(undefined)
      // Every crate and task below this level can follow it.
      void queryClient.invalidateQueries({ queryKey: decisionModesQueryKey(workspace) })
    },
  })
  const { isPending, reset } = save
  useEffect(() => {
    if (canEdit) return
    setChoice(undefined)
    // A save on its way still settles, and its reply still updates the read.
    if (!isPending) reset()
  }, [canEdit, isPending, reset])
  // A workspace that has no choice of its own runs as its effective mode, Ask.
  const saved = setting ? (setting.mode ?? (level === 'workspace' ? setting.effective_mode : null)) : undefined
  const selected = choice === undefined || !canEdit ? saved : choice
  const changed = setting !== undefined && selected !== saved
  // With Inherit chosen on a level that has its own mode, the read does not
  // say which mode the parent gives.
  const shown: DecisionMode | undefined =
    !setting || selected === undefined
      ? undefined
      : selected === null
        ? setting.mode === null
          ? setting.effective_mode
          : undefined
        : selected
  return {
    selected,
    shown,
    changed,
    allowsLess: changed && selected != null && setting !== undefined && reach[selected] < reach[setting.effective_mode],
    save,
    choose: (mode: DecisionMode | null) => {
      save.reset()
      setChoice(mode)
    },
    cancel: () => {
      // A save on its way keeps its choice until its reply comes.
      if (save.isPending) return
      save.reset()
      setChoice(undefined)
    },
    submit: () => {
      if (canEdit && changed && selected !== undefined && !save.isPending) save.mutate(selected)
    },
  }
}

type Choice = ReturnType<typeof useModeChoice>

function Facts({ mode }: { mode: DecisionMode | undefined }) {
  return (
    <div aria-live="polite">
      {mode ? (
        <dl className="divide-y divide-border">
          {facts(mode).map(([label, conveyor]) => (
            <div key={label} className="flex items-baseline justify-between gap-4 py-2 text-sm first:pt-0 last:pb-0">
              <dt className="min-w-0 text-foreground">{label}</dt>
              <dd className={cn('shrink-0', conveyor ? 'text-muted' : 'font-medium text-foreground')}>
                {conveyor ? 'Conveyor decides' : 'A person decides'}
              </dd>
            </div>
          ))}
        </dl>
      ) : (
        <p className="text-sm text-muted">Uses the mode of the crate or workspace</p>
      )}
    </div>
  )
}

function SaveFooter({ choice }: { choice: Choice }) {
  if (!choice.changed) return null
  const { save } = choice
  return (
    <form
      className="space-y-2 border-t border-border pt-3"
      onSubmit={(event) => {
        event.preventDefault()
        choice.submit()
      }}
    >
      {choice.allowsLess && (
        <p className="text-xs text-muted">You must adopt or dismiss each waiting choice that goes beyond this mode.</p>
      )}
      {save.error != null && (
        <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
          Conveyor did not confirm the change. {save.error.message}
        </p>
      )}
      <div className="flex justify-end gap-2">
        <Button type="button" size="sm" variant="ghost" disabled={save.isPending} onClick={choice.cancel}>
          Cancel
        </Button>
        <Button type="submit" size="sm" disabled={save.isPending}>
          {save.isPending ? 'Saving' : 'Save mode'}
        </Button>
      </div>
    </form>
  )
}

// The workspace card: the choice sits in the header, the facts below it.
function WorkspaceMode({ read, ...props }: Props & { read: Read }) {
  const titleId = useId()
  const canEdit = useWorkspaceCapability('confirm_documents')
  const setting = read.data
  const choice = useModeChoice(props, setting, canEdit)
  return (
    <Card>
      <section aria-labelledby={titleId} data-decision-mode={props.level}>
        <CardHeader className="flex-wrap items-center">
          <div className="flex min-w-0 items-baseline gap-2" data-effective-mode={setting?.effective_mode}>
            <CardTitle id={titleId}>Decision mode</CardTitle>
            {setting && <span className="text-xs text-faint">{sourceText(props.level, setting.source)}</span>}
          </div>
          {setting &&
            (canEdit ? (
              <ChoiceSegments
                label="Decision mode"
                options={modes}
                value={choice.selected ?? undefined}
                onChange={choice.choose}
                disabled={choice.save.isPending}
                className="max-sm:w-full"
              />
            ) : (
              <span className="text-sm font-medium text-foreground">{modeLabel(setting.effective_mode)}</span>
            ))}
        </CardHeader>
        <CardContent className="space-y-3">
          <ReadState read={read} />
          {setting && <Facts mode={choice.shown} />}
          <SaveFooter choice={choice} />
        </CardContent>
      </section>
    </Card>
  )
}

// A task or a crate: one line that opens in place to the facts and the choices.
function ModeLine({ read, ...props }: Props & { read: Read }) {
  const titleId = useId()
  const panelId = useId()
  const [open, setOpen] = useState(false)
  const canEdit = useWorkspaceCapability('confirm_documents')
  const setting = read.data
  const choice = useModeChoice(props, setting, canEdit)
  const options: { value: DecisionMode | null; label: string }[] = [{ value: null, label: 'Inherit' }, ...modes]
  return (
    <Card>
      <section aria-labelledby={titleId} data-decision-mode={props.level}>
        {setting ? (
          <button
            type="button"
            aria-expanded={open}
            aria-controls={panelId}
            onClick={() => {
              // Closing the line drops a choice that nobody saved. A save on
              // its way stays, so reopening shows it and then its reply.
              if (open) choice.cancel()
              setOpen(!open)
            }}
            className="flex w-full items-center gap-3 rounded-lg px-4 py-3 text-left text-sm hover:bg-surface focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary"
          >
            <span id={titleId} className="shrink-0 font-medium text-foreground">
              Decision mode
            </span>
            <span
              className="ml-auto flex min-w-0 flex-wrap items-baseline justify-end gap-x-2"
              data-effective-mode={setting.effective_mode}
            >
              <span className="text-foreground">{modeLabel(setting.effective_mode)}</span>
              <span className="text-xs text-faint">{sourceText(props.level, setting.source)}</span>
            </span>
            <ChevronDown className={cn('size-4 shrink-0 text-faint transition-transform', open && 'rotate-180')} />
          </button>
        ) : (
          <div className="space-y-2 px-4 py-3">
            <p id={titleId} className="text-sm font-medium text-foreground">
              Decision mode
            </p>
            <ReadState read={read} />
          </div>
        )}
        {setting && open && (
          // The panel can sit in a narrow side column on a wide screen, so the four
          // choices follow the panel's width and not the screen's.
          <div id={panelId} className="@container space-y-3 border-t border-border px-4 py-3">
            {canEdit && (
              <ChoiceSegments
                label="Decision mode"
                options={options}
                value={choice.selected}
                onChange={choice.choose}
                disabled={choice.save.isPending}
                className="grid-flow-row grid-cols-2 @min-[22rem]:grid-flow-col @min-[22rem]:grid-cols-none"
              />
            )}
            <Facts mode={choice.shown} />
            <SaveFooter choice={choice} />
          </div>
        )}
      </section>
    </Card>
  )
}
