import { useQuery } from '@tanstack/react-query'
import { type ReactNode, useId } from 'react'
import { fetchDecisionMode } from '../../lib/api'
import { decisionModeQueryKey } from '../../lib/query-keys'
import type {
  ConfigWarning,
  ExecutionPolicy,
  LaterRoundReview,
  RiskMode,
  RiskTier,
  RiskTierTable,
  VerificationScope,
  WorkspaceConfigDocument,
  WorkspaceRefreshReview,
} from '../../lib/types'
import { cn } from '../../lib/utils'
import { Card, CardContent, CardHeader, CardTitle } from '../ui/card'
import { Input, Select } from '../ui/input'
import { Switch } from '../ui/switch'

type FieldError = { field: string; message: string }

// The value the configuration read serves. A document that states neither key
// takes the server's own default, Planning needed. The legacy alias is read
// only when the key is absent.
export function servedDefaultPlanState(execution: ExecutionPolicy): ExecutionPolicy['default_plan_state'] {
  if (execution.default_plan_state) return execution.default_plan_state
  const legacy = (execution as { spec_approval?: unknown }).spec_approval
  return legacy === false ? 'not_required' : 'needed'
}

/**
 * A choice drawn as joined segments. The inputs are native radios, so the
 * arrow keys move between choices and a screen reader reads them as one group.
 */
export function ChoiceSegments<T extends string | null>({
  label,
  options,
  value,
  onChange,
  disabled,
  className,
}: {
  label: string
  options: ReadonlyArray<{ value: T; label: string }>
  value: T | undefined
  onChange: (value: T) => void
  disabled?: boolean
  className?: string
}) {
  const name = useId()
  return (
    <div
      role="radiogroup"
      aria-label={label}
      aria-disabled={disabled || undefined}
      className={cn(
        'grid auto-cols-fr grid-flow-col gap-0.5 rounded-lg bg-surface p-0.5 [[data-theme=dark]_&]:bg-background',
        className,
      )}
    >
      {options.map((option) => {
        const checked = option.value === value
        return (
          <label
            key={String(option.value)}
            className={cn(
              'relative flex min-h-8 cursor-pointer items-center justify-center whitespace-nowrap rounded-md px-2.5 text-center text-sm font-medium transition-colors pointer-coarse:min-h-10 has-focus-visible:outline-2 has-focus-visible:outline-offset-1 has-focus-visible:outline-primary',
              checked
                ? 'bg-card text-foreground shadow-sm ring-1 ring-edge [[data-theme=dark]_&]:bg-raised'
                : 'text-muted hover:text-foreground',
              disabled && 'cursor-not-allowed opacity-60',
            )}
          >
            {/* The radio covers its whole segment, so a click anywhere on it chooses it. */}
            <input
              type="radio"
              name={name}
              className="absolute inset-0 m-0 cursor-pointer appearance-none opacity-0 disabled:cursor-not-allowed"
              checked={checked}
              disabled={disabled}
              onChange={() => onChange(option.value)}
            />
            {option.label}
          </label>
        )
      })}
    </div>
  )
}

// The small "?" mark that shows a hint on hover, as the settings fields draw it.
function HintMark({ text }: { text: string }) {
  return (
    <span
      title={text}
      aria-hidden
      className="inline-flex size-3.5 shrink-0 cursor-help items-center justify-center rounded-full border border-edge text-[11px] font-semibold text-faint"
    >
      ?
    </span>
  )
}

/**
 * One setting: a short name on the left and its control on the right. The
 * control reads the second line and the hint as its description, so a screen
 * reader hears the same text that a sighted person sees.
 */
export function SettingRow({
  label,
  detail,
  hint,
  wide,
  errors = [],
  children,
}: {
  label: string
  detail?: string
  hint?: string
  // A two-choice control gets its own full-width line on a phone.
  wide?: boolean
  errors?: FieldError[]
  children: (described: { 'aria-describedby'?: string }) => ReactNode
}) {
  const id = useId()
  const describedBy = [detail && `${id}-detail`, hint && `${id}-hint`].filter(Boolean).join(' ') || undefined
  return (
    <div className="py-3 first:pt-0 last:pb-0">
      <div className={cn('flex items-center justify-between gap-4', wide && 'max-sm:flex-col max-sm:items-stretch')}>
        <div className="min-w-0">
          <p className="flex items-center gap-1.5 text-sm text-foreground">
            {label}
            {hint && <HintMark text={hint} />}
          </p>
          {detail && (
            <p id={`${id}-detail`} className="text-xs text-faint">
              {detail}
            </p>
          )}
          {hint && (
            <span id={`${id}-hint`} className="sr-only">
              {hint}
            </span>
          )}
        </div>
        <div className={cn('flex shrink-0 items-center gap-2', wide && 'max-sm:w-full max-sm:[&>*]:w-full')}>
          {children({ 'aria-describedby': describedBy })}
        </div>
      </div>
      {errors.map((error) => (
        <p key={error.field + error.message} role="alert" className="mt-1 text-xs text-failure">
          {error.message}
        </p>
      ))}
    </div>
  )
}

function SettingsCard({
  title,
  note,
  control,
  children,
}: {
  title: string
  note?: string
  control?: ReactNode
  children?: ReactNode
}) {
  return (
    <Card>
      <CardHeader className="flex-wrap items-center">
        <div className="flex min-w-0 items-baseline gap-2">
          <CardTitle>{title}</CardTitle>
          {note && <span className="text-xs text-faint">{note}</span>}
        </div>
        {control}
      </CardHeader>
      {children && <CardContent className="divide-y divide-border">{children}</CardContent>}
    </Card>
  )
}

const reviewScopes = [
  { value: 'delta', label: 'New changes' },
  { value: 'full', label: 'Everything' },
] as const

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

// A tier's verification scope choices. Not set states no scope, so the tier
// keeps whatever a lower tier or a branch rule asks for.
const verificationScopes: Array<{ value: VerificationScope | ''; label: string }> = [
  { value: '', label: 'Not set' },
  { value: 'narrow', label: 'Narrow' },
  { value: 'standard', label: 'Standard' },
  { value: 'full', label: 'Full' },
]

// The table a policy turned on without a stated table uses.
const defaultRiskTiers: RiskTierTable = {
  low: { agent_reviews: 1, human_approvals: 0 },
  medium: { agent_reviews: 1, human_approvals: 1 },
  high: { agent_reviews: 2, human_approvals: 2 },
}

// Every number and duration field has one width, with its value on the right.
// The hidden stepper of a number field leaves no gap beside the value.
const fieldClass =
  'w-24 text-right tabular-nums [appearance:textfield] [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none'
const numberClass = fieldClass
const durationClass = fieldClass

/**
 * The Policy tab: one column of cards, one row per setting. Every control
 * edits the workspace draft, so the save bar, Discard and the tab dots work as
 * they do on the other tabs. The decision mode card comes in from the page
 * because it saves by itself.
 */
export function PolicyTab({
  workspace,
  decisionMode,
  draft,
  setDraft,
  errors,
  warnings,
  riskChanged,
}: {
  workspace: string
  decisionMode: ReactNode
  draft: WorkspaceConfigDocument
  setDraft: (value: WorkspaceConfigDocument) => void
  errors: FieldError[]
  warnings: ConfigWarning[]
  riskChanged: boolean
}) {
  const update = (change: Partial<WorkspaceConfigDocument>) => setDraft({ ...draft, ...change })
  const fieldErrors = (field: string) => errors.filter((error) => error.field === field)
  return (
    <div className="space-y-4">
      {decisionMode}
      <ApprovalCard workspace={workspace} draft={draft} update={update} />
      <ReviewCard draft={draft} update={update} fieldErrors={fieldErrors} />
      <RiskPolicyCard
        draft={draft}
        setDraft={setDraft}
        errors={errors.filter((error) => error.field.startsWith('risk_policy'))}
        // A warning describes the saved policy, so an unsaved edit hides it
        // until the next save answers again.
        warnings={riskChanged ? [] : warnings.filter((warning) => warning.field === 'risk_policy')}
      />
      <TimeLimitsCard draft={draft} update={update} />
      <Card>
        <CardContent>
          {/* Live workspace policy: the next work order read states it, and no
              task freezes it. The server judges the text as typed. */}
          <SettingRow
            label="Agents report progress every"
            detail="1m to 60m, or 0 for off. Current tasks too."
            errors={fieldErrors('execution.progress_report_interval')}
          >
            {(described) => (
              <Input
                {...described}
                aria-label="Progress report interval"
                aria-invalid={fieldErrors('execution.progress_report_interval').length > 0 || undefined}
                className={durationClass}
                value={draft.execution.progress_report_interval ?? ''}
                onChange={(event) =>
                  update({ execution: { ...draft.execution, progress_report_interval: event.target.value } })
                }
              />
            )}
          </SettingRow>
        </CardContent>
      </Card>
    </div>
  )
}

type Update = (change: Partial<WorkspaceConfigDocument>) => void

// The optional keys that turn one approval on for Auto or Product-only mode.
type ModeApprovalKey =
  | 'auto_plan_approval'
  | 'auto_merge_approval'
  | 'product_only_plan_approval'
  | 'product_only_merge_approval'

// Plan and merge approval for new tasks, with one column for each decision
// mode. Each switch edits only its own mode's key.
function ApprovalCard({
  workspace,
  draft,
  update,
}: {
  workspace: string
  draft: WorkspaceConfigDocument
  update: Update
}) {
  const mode = useQuery({
    queryKey: decisionModeQueryKey(workspace, 'workspace', workspace),
    queryFn: ({ signal }) => fetchDecisionMode(workspace, 'workspace', workspace, signal),
    enabled: Boolean(workspace),
  }).data?.effective_mode
  const execution = draft.execution
  // Off leaves the key undefined, which JSON drops, so a save omits it as the
  // server serves it. The key also keeps its place, so a saved switch turned
  // off and on again reads as unchanged.
  const setModeApproval = (key: ModeApprovalKey, checked: boolean) =>
    update({ execution: { ...execution, [key]: checked ? true : undefined } })
  const modeCell = (key: ModeApprovalKey): [boolean, (checked: boolean) => void] => [
    execution[key] ?? false,
    (checked) => setModeApproval(key, checked),
  ]
  const columns = [
    { label: 'Ask', active: mode === 'ask' },
    { label: 'Auto', active: mode === 'auto' },
    { label: 'Product-only', active: mode === 'product_only' },
  ]
  const rows: Array<{ label: string; detail?: string; cells: [boolean, (checked: boolean) => void][] }> = [
    {
      label: 'Plan approval',
      cells: [
        [
          servedDefaultPlanState(execution) === 'needed',
          (checked) => update({ execution: { ...execution, default_plan_state: checked ? 'needed' : 'not_required' } }),
        ],
        modeCell('auto_plan_approval'),
        modeCell('product_only_plan_approval'),
      ],
    },
    {
      label: 'Merge approval',
      detail: 'Risk review can also require it',
      cells: [
        [execution.merge_approval, (checked) => update({ execution: { ...execution, merge_approval: checked } })],
        modeCell('auto_merge_approval'),
        modeCell('product_only_merge_approval'),
      ],
    },
  ]
  const grid =
    'grid grid-cols-[minmax(0,1fr)_2.75rem_2.75rem_4.75rem] items-center gap-x-1.5 sm:grid-cols-[minmax(0,1fr)_6rem_6rem_6rem] sm:gap-x-2'
  return (
    <Card>
      {/* The column labels share the title's line and the switches' columns. */}
      <div className={cn(grid, 'border-b border-border px-4 py-3')}>
        <CardTitle>New tasks wait for</CardTitle>
        {columns.map((column) => (
          <span
            key={column.label}
            aria-current={column.active || undefined}
            className={cn('text-center text-xs', column.active ? 'font-medium text-foreground' : 'text-faint')}
          >
            {column.label}
          </span>
        ))}
      </div>
      <CardContent className="divide-y divide-border">
        {rows.map((row) => (
          <div key={row.label} className={cn(grid, 'py-3 first:pt-0 last:pb-0')}>
            <div className="min-w-0">
              <p className="text-sm text-foreground">{row.label}</p>
              {row.detail && <p className="text-xs text-faint">{row.detail}</p>}
            </div>
            {row.cells.map(([checked, onChange], index) => (
              <span key={columns[index].label} className="flex justify-center">
                <Switch aria-label={`${row.label} in ${columns[index].label}`} checked={checked} onChange={onChange} />
              </span>
            ))}
          </div>
        ))}
      </CardContent>
    </Card>
  )
}

function ReviewCard({
  draft,
  update,
  fieldErrors,
}: {
  draft: WorkspaceConfigDocument
  update: Update
  fieldErrors: (field: string) => FieldError[]
}) {
  const review = draft.review
  const polishSkip = draft.advisory_polish_skip_review ?? false
  return (
    <SettingsCard title="Review" note="New tasks">
      <SettingRow label="Reviewers per round">
        {(described) => (
          <Input
            {...described}
            aria-label="Reviewers per round"
            type="number"
            min={1}
            className={numberClass}
            value={review.seats.length}
            onChange={(event) => {
              const count = Math.max(1, Number(event.target.value) || 1)
              update({ review: { ...review, seats: Array.from({ length: count }, () => ({})) } })
            }}
          />
        )}
      </SettingRow>
      <SettingRow label="Each reviewer uses a different model" hint="Names are self-reported and never verified.">
        {(described) => (
          <Switch
            {...described}
            aria-label="Each reviewer uses a different model"
            checked={review.distinct_models ?? false}
            onChange={(checked) => {
              // Off omits the key, matching the fetched document, so the draft reads as unchanged.
              const { distinct_models: _off, ...rest } = review
              update({ review: checked ? { ...rest, distinct_models: true } : rest })
            }}
          />
        )}
      </SettingRow>
      <SettingRow label="End the round at the first rejection">
        {(described) => (
          <Switch
            {...described}
            aria-label="End the round at the first rejection"
            checked={review.fail_fast ?? false}
            onChange={(checked) => update({ review: { ...review, fail_fast: checked } })}
          />
        )}
      </SettingRow>
      <SettingRow label="Rounds before a person steps in">
        {(described) => (
          <Input
            {...described}
            aria-label="Rounds before a person steps in"
            type="number"
            min={1}
            className={numberClass}
            value={draft.max_bounces}
            onChange={(event) => update({ max_bounces: Number(event.target.value) })}
          />
        )}
      </SettingRow>
      <SettingRow label="After requested changes, review" wide errors={fieldErrors('later_round_review')}>
        {() => (
          <ChoiceSegments<LaterRoundReview>
            label="After requested changes, review"
            options={reviewScopes}
            value={draft.later_round_review ?? 'delta'}
            onChange={(value) => update({ later_round_review: value })}
          />
        )}
      </SettingRow>
      <SettingRow label="If the branch moves after approval, review" wide errors={fieldErrors('refresh_review')}>
        {() => (
          <ChoiceSegments<WorkspaceRefreshReview>
            label="If the branch moves after approval, review"
            options={reviewScopes}
            value={draft.refresh_review ?? 'delta'}
            onChange={(value) => update({ refresh_review: value })}
          />
        )}
      </SettingRow>
      <SettingRow
        label="Minor fixes skip another review"
        hint="Applies when the approved round has only P3 and P4 findings."
      >
        {(described) => (
          <Switch
            {...described}
            aria-label="Minor fixes skip another review"
            checked={polishSkip}
            onChange={(checked) => update({ advisory_polish_skip_review: checked })}
          />
        )}
      </SettingRow>
      {/* Hidden while the switch is off. The saved value stays as it is. */}
      {polishSkip && (
        <SettingRow label="Largest minor fix">
          {(described) => (
            <>
              <Input
                {...described}
                aria-label="Largest minor fix in lines"
                type="number"
                min={1}
                className={numberClass}
                value={draft.advisory_polish_max_lines ?? 200}
                onChange={(event) => {
                  const parsed = Number.parseInt(event.target.value, 10)
                  update({ advisory_polish_max_lines: Number.isFinite(parsed) ? parsed : 200 })
                }}
              />
              <span className="text-sm text-muted">lines</span>
            </>
          )}
        </SettingRow>
      )}
    </SettingsCard>
  )
}

// A workspace with no risk policy reads as Off, and the draft keeps the key
// absent until a person chooses a mode, so an unrelated save does not write it.
function RiskPolicyCard({
  draft,
  setDraft,
  errors,
  warnings,
}: {
  draft: WorkspaceConfigDocument
  setDraft: (value: WorkspaceConfigDocument) => void
  errors: FieldError[]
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
  // Not set removes the key, so a saved table keeps the tier's scope unset.
  const setScope = (tier: RiskTier, value: string) => {
    const { verification_scope: _unset, ...row } = tiers[tier]
    const next = value === '' ? row : { ...row, verification_scope: value as VerificationScope }
    setDraft({ ...draft, risk_policy: { mode, tiers: { ...tiers, [tier]: next } } })
  }
  const hasBody = mode !== 'off' || errors.length > 0 || warnings.length > 0
  return (
    <Card>
      <CardHeader className="flex-wrap items-center">
        <div className="flex min-w-0 items-baseline gap-2">
          <CardTitle>Risk review</CardTitle>
          <span className="text-xs text-faint">New tasks</span>
        </div>
        <ChoiceSegments<RiskMode>
          label="Risk mode"
          options={riskModes}
          value={mode}
          onChange={setMode}
          className="max-sm:w-full"
        />
      </CardHeader>
      {hasBody && (
        <CardContent className="space-y-3">
          {mode !== 'off' && (
            <table className="w-full text-sm" aria-label="Risk tier requirements">
              <thead>
                <tr className="text-xs text-faint">
                  <th scope="col" className="pb-2 text-left font-normal">
                    <span className="sr-only">Tier</span>
                  </th>
                  <th scope="col" className="w-24 pb-2 text-right font-normal max-sm:w-16">
                    Reviewers
                  </th>
                  <th scope="col" className="w-24 pb-2 text-right font-normal max-sm:w-16">
                    Approvals
                  </th>
                  <th scope="col" className="w-28 pb-2 pl-2 text-right font-normal max-sm:w-24">
                    Verification
                  </th>
                </tr>
              </thead>
              <tbody>
                {riskTiers.map((tier) => (
                  <tr key={tier.value} className="border-t border-border">
                    <th scope="row" className="py-2 text-left font-normal text-foreground">
                      {tier.label}
                    </th>
                    <td className="py-2 text-right">
                      <Input
                        aria-label={`${tier.label} agent reviews`}
                        type="number"
                        min={1}
                        step={1}
                        className={cn(numberClass, 'max-sm:w-16')}
                        value={tiers[tier.value].agent_reviews}
                        onChange={(event) => setCount(tier.value, 'agent_reviews', event.target.value)}
                      />
                    </td>
                    <td className="py-2 pl-2 text-right">
                      <Input
                        aria-label={`${tier.label} human approvals`}
                        type="number"
                        min={0}
                        step={1}
                        className={cn(numberClass, 'max-sm:w-16')}
                        value={tiers[tier.value].human_approvals}
                        onChange={(event) => setCount(tier.value, 'human_approvals', event.target.value)}
                      />
                    </td>
                    <td className="py-2 pl-2 text-right">
                      <Select
                        aria-label={`${tier.label} verification scope`}
                        className="w-28 max-sm:w-24"
                        value={tiers[tier.value].verification_scope ?? ''}
                        onChange={(event) => setScope(tier.value, event.target.value)}
                      >
                        {verificationScopes.map((scope) => (
                          <option key={scope.value} value={scope.value}>
                            {scope.label}
                          </option>
                        ))}
                      </Select>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          {mode === 'record' && (
            <p className="text-xs text-faint">These numbers do not change reviews or merges yet.</p>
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
      )}
    </Card>
  )
}

function TimeLimitsCard({ draft, update }: { draft: WorkspaceConfigDocument; update: Update }) {
  const stages = [
    { key: 'spec', label: 'Planning', name: 'Plan stage timeout' },
    { key: 'implement', label: 'Implementation', name: 'Implementation stage timeout' },
    { key: 'review', label: 'Review', name: 'Review stage timeout' },
  ] as const
  return (
    <SettingsCard title="Time limits" note="New tasks">
      {stages.map((stage) => (
        <SettingRow key={stage.key} label={stage.label}>
          {(described) => (
            <Input
              {...described}
              aria-label={stage.name}
              className={durationClass}
              value={draft.stage_timeouts[stage.key]}
              onChange={(event) =>
                update({ stage_timeouts: { ...draft.stage_timeouts, [stage.key]: event.target.value } })
              }
            />
          )}
        </SettingRow>
      ))}
    </SettingsCard>
  )
}
