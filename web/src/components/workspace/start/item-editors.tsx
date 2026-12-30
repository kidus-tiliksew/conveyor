import { Plus, X } from 'lucide-react'
import { type ReactNode, useEffect, useId, useRef, useState } from 'react'
import { freshId, interviewLine } from '../../../lib/interview'
import type {
  InterviewDecision,
  InterviewDecisionEffects,
  InterviewRequirement,
  InterviewState,
} from '../../../lib/types'
import { Button } from '../../ui/button'
import { Input, Select, Textarea } from '../../ui/input'
import { type Busy, outlineKey, useReportUnsaved } from './unsaved'

function EditorFrame({
  label,
  busy,
  ready,
  unsaved,
  onSave,
  onCancel,
  children,
}: {
  label: string
  busy: Busy
  ready: boolean
  /** What the person typed, or nothing while the form still matches the draft. */
  unsaved: string
  onSave: () => void
  onCancel: () => void
  children: ReactNode
}) {
  const ref = useRef<HTMLFormElement>(null)
  useReportUnsaved(outlineKey, label, unsaved)
  useEffect(() => {
    ref.current?.querySelector<HTMLElement>('textarea, input')?.focus()
    ref.current?.scrollIntoView({ block: 'nearest' })
  }, [])
  return (
    <form
      ref={ref}
      aria-label={label}
      className="space-y-3 rounded-lg border border-primary/50 bg-card p-4 shadow-sm"
      onSubmit={(event) => {
        event.preventDefault()
        if (ready && !busy) onSave()
      }}
    >
      <fieldset disabled={Boolean(busy)} className="min-w-0 space-y-3 border-0 p-0">
        {children}
      </fieldset>
      <div className="flex gap-2">
        <Button type="submit" disabled={Boolean(busy) || !ready}>
          {busy === 'saving' ? 'Saving' : 'Save'}
        </Button>
        <Button type="button" variant="ghost" disabled={Boolean(busy)} onClick={onCancel}>
          Cancel
        </Button>
      </div>
    </form>
  )
}

function TextField({
  label,
  value,
  rows = 2,
  required,
  onChange,
}: {
  label: string
  value: string
  rows?: number
  required?: boolean
  onChange: (value: string) => void
}) {
  const id = useId()
  return (
    <label className="block" htmlFor={id}>
      <span className="mb-1 block text-xs font-medium text-muted">{label}</span>
      <Textarea
        id={id}
        aria-required={required}
        value={value}
        rows={rows}
        className="min-h-0"
        onChange={(event) => onChange(event.target.value)}
      />
    </label>
  )
}

function Lines({
  legend,
  name,
  lines,
  add,
  onChange,
}: {
  legend: string
  name: string
  lines: { id: string; text: string }[]
  add: () => { id: string; text: string }
  onChange: (lines: { id: string; text: string }[]) => void
}) {
  return (
    <fieldset className="min-w-0 space-y-2 border-0 p-0">
      <legend className="mb-1 text-xs font-medium text-muted">{legend}</legend>
      {lines.map((line, index) => (
        <div key={line.id} className="flex items-start gap-1">
          <Textarea
            aria-label={`${name} ${index + 1}`}
            value={line.text}
            rows={2}
            className="min-h-0"
            onChange={(event) =>
              onChange(lines.map((item) => (item.id === line.id ? { ...item, text: event.target.value } : item)))
            }
          />
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label={`Remove ${name.toLowerCase()} ${index + 1}`}
            onClick={() => onChange(lines.filter((item) => item.id !== line.id))}
          >
            <X />
          </Button>
        </div>
      ))}
      <Button type="button" variant="ghost" size="sm" onClick={() => onChange([...lines, add()])}>
        <Plus /> Add {name.toLowerCase()}
      </Button>
    </fieldset>
  )
}

const trimmed = (lines: { id: string; text: string }[]) =>
  lines.map((line) => ({ ...line, text: line.text.trim() })).filter((line) => line.text)

export function RequirementEditor({
  state,
  item,
  isNew,
  busy,
  onSave,
  onCancel,
}: {
  state: InterviewState
  item: InterviewRequirement
  isNew: boolean
  busy: Busy
  onSave: (item: InterviewRequirement, text: string) => void
  onCancel: () => void
}) {
  const [text, setText] = useState(item.text)
  const [checks, setChecks] = useState(item.acceptance_criteria)
  const next = { ...item, text: text.trim(), acceptance_criteria: trimmed(checks) }
  const changed = text !== item.text || JSON.stringify(checks) !== JSON.stringify(item.acceptance_criteria)
  const summary = [next.text, ...next.acceptance_criteria.map((check) => `Check: ${check.text}`)].join('\n')
  return (
    <EditorFrame
      label={isNew ? 'New requirement' : 'Edit requirement'}
      busy={busy}
      ready={Boolean(next.text) && changed}
      unsaved={changed ? summary || 'Empty text' : ''}
      onSave={() => onSave(next, summary)}
      onCancel={onCancel}
    >
      <TextField label="What people can do" required value={text} rows={3} onChange={setText} />
      <Lines
        legend="How you check that it works"
        name="Check"
        lines={checks}
        add={() => ({ id: freshId(state, 'dash-check'), text: '' })}
        onChange={setChecks}
      />
    </EditorFrame>
  )
}

export function NotesEditor({
  notes,
  busy,
  onSave,
  onCancel,
}: {
  notes: string[]
  busy: Busy
  onSave: (notes: string[], text: string) => void
  onCancel: () => void
}) {
  const [lines, setLines] = useState(() => notes.map((text, index) => ({ id: String(index), text })))
  const next = trimmed(lines).map((line) => line.text)
  const changed = JSON.stringify(lines.map((line) => line.text)) !== JSON.stringify(notes)
  return (
    <EditorFrame
      label="Edit what must stay"
      busy={busy}
      ready={changed}
      unsaved={changed ? next.join('\n') || 'No line' : ''}
      onSave={() => onSave(next, next.join('\n') || 'No line')}
      onCancel={onCancel}
    >
      <Lines
        legend="What must stay as it is"
        name="Line"
        lines={lines}
        add={() => ({ id: crypto.randomUUID(), text: '' })}
        onChange={setLines}
      />
    </EditorFrame>
  )
}

const detailFields = [
  ['summary', 'Short summary'],
  ['alternatives_rejected', 'Other ways that you turned down'],
  ['target_state', 'How it is when the change is done'],
  ['transition_rules', 'Rules while the change is in progress'],
  ['rollback_plan', 'How to go back'],
] as const

const effectFields = [
  ['requirements', 'Effect on confirmed requirements'],
  ['cost', 'Effect on cost'],
  ['data_access', 'Effect on access to data'],
  ['irreversible_acts', 'Acts that nobody can undo'],
] as const

// An empty optional text is left out, unless the draft already holds the field.
// An absent field states nothing, and Build reads it that way.
function optional<T extends object, K extends keyof T>(target: T, key: K, value: string) {
  if (value === (target[key] ?? '')) return
  if (value.trim()) target[key] = value.trim() as T[K]
  else if (key in target) target[key] = '' as T[K]
}

// Text that nobody changed goes back exactly as it was, also its outer spaces.
const edited = (value: string, original: string) => (value === original ? original : value.trim())

export function DecisionEditor({
  state,
  item,
  busy,
  onSave,
  onCancel,
}: {
  state: InterviewState
  item: InterviewDecision
  busy: Busy
  onSave: (item: InterviewDecision, text: string) => void
  onCancel: () => void
}) {
  const kindId = useId()
  const [form, setForm] = useState({
    statement: item.statement,
    rationale: item.rationale,
    storage_notes: item.storage_notes,
    dependency_notes: item.dependency_notes,
  })
  const [kind, setKind] = useState<'' | 'standard' | 'architecture'>(item.kind ?? '')
  const [details, setDetails] = useState<Record<string, string>>(() =>
    Object.fromEntries(detailFields.map(([key]) => [key, item[key] ?? ''])),
  )
  const [effects, setEffects] = useState<Record<string, string>>(() =>
    Object.fromEntries(effectFields.map(([key]) => [key, item.effects?.[key] ?? ''])),
  )
  const [links, setLinks] = useState(item.requirement_ids)

  const next: InterviewDecision = {
    ...item,
    statement: edited(form.statement, item.statement),
    rationale: edited(form.rationale, item.rationale),
    storage_notes: edited(form.storage_notes, item.storage_notes),
    dependency_notes: edited(form.dependency_notes, item.dependency_notes),
    requirement_ids: links,
  }
  if (kind) next.kind = kind
  else delete next.kind
  for (const [key] of detailFields) optional(next, key, details[key])
  const nextEffects: InterviewDecisionEffects = { ...item.effects }
  for (const [key] of effectFields) optional(nextEffects, key, effects[key])
  if (item.effects || Object.keys(nextEffects).length > 0) next.effects = nextEffects
  const changed = JSON.stringify(next) !== JSON.stringify(item)
  const summary = [
    next.statement,
    next.rationale,
    next.storage_notes,
    next.dependency_notes,
    ...detailFields.map(([key]) => next[key]),
    ...effectFields.map(([key]) => next.effects?.[key]),
  ]
    .filter(Boolean)
    .join('\n')
  const field = (key: keyof typeof form) => (value: string) => setForm({ ...form, [key]: value })
  return (
    <EditorFrame
      label="Edit proposed decision"
      busy={busy}
      ready={Boolean(next.statement.trim()) && changed}
      unsaved={changed ? summary || 'Empty text' : ''}
      onSave={() => onSave(next, summary)}
      onCancel={onCancel}
    >
      <TextField label="Decision" required value={form.statement} rows={3} onChange={field('statement')} />
      <TextField label="Why" value={form.rationale} onChange={field('rationale')} />
      <TextField
        label="How stored data stays separate and safe to change"
        value={form.storage_notes}
        onChange={field('storage_notes')}
      />
      <TextField
        label="How outside services stay replaceable"
        value={form.dependency_notes}
        onChange={field('dependency_notes')}
      />
      <details className="rounded-md border border-border px-3 py-2">
        <summary className="cursor-pointer text-sm font-medium">More details</summary>
        <div className="mt-3 space-y-3">
          <label className="block" htmlFor={kindId}>
            <span className="mb-1 block text-xs font-medium text-muted">Kind</span>
            <Select id={kindId} value={kind} onChange={(event) => setKind(event.target.value as typeof kind)}>
              <option value="">Not stated</option>
              <option value="standard">Routine choice</option>
              <option value="architecture">Architecture choice that is hard to change</option>
            </Select>
          </label>
          {detailFields.map(([key, label]) => (
            <TextField
              key={key}
              label={label}
              value={details[key]}
              onChange={(value) => setDetails({ ...details, [key]: value })}
            />
          ))}
          {effectFields.map(([key, label]) => (
            <label key={key} className="block" htmlFor={`${kindId}-${key}`}>
              <span className="mb-1 block text-xs font-medium text-muted">{label}</span>
              <Input
                id={`${kindId}-${key}`}
                value={effects[key]}
                onChange={(event) => setEffects({ ...effects, [key]: event.target.value })}
              />
            </label>
          ))}
          <fieldset className="min-w-0 space-y-1 border-0 p-0">
            <legend className="mb-1 text-xs font-medium text-muted">Requirements that it serves</legend>
            {state.requirements.map((requirement) => (
              <label key={requirement.id} className="flex items-start gap-2 text-sm">
                <input
                  type="checkbox"
                  className="mt-1 shrink-0 accent-primary"
                  checked={links.includes(requirement.id)}
                  onChange={(event) =>
                    setLinks(
                      event.target.checked
                        ? [...links, requirement.id]
                        : links.filter((link) => link !== requirement.id),
                    )
                  }
                />
                <span className="min-w-0 wrap-anywhere">{interviewLine(requirement.text)}</span>
              </label>
            ))}
          </fieldset>
        </div>
      </details>
    </EditorFrame>
  )
}
