import { useQuery } from '@tanstack/react-query'
import {
  CalendarDays,
  Check,
  ChevronLeft,
  ChevronRight,
  CircleDot,
  ClipboardList,
  Code2,
  GitBranch,
  Search,
  SlidersHorizontal,
  UserRound,
  X,
} from 'lucide-react'
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { companionLabel } from '../../lib/activity'
import { fetchRequirements, fetchSystemDesigns } from '../../lib/api'
import { planStateLabels, planStates, taskStateLabels } from '../../lib/contracts'
import { useWorkspace, useWorkspaceMembers, useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { Input } from '../ui/input'
import { useAssignableCompanions } from './use-assignable-companions'

export type UpdatedWindow = 'any' | '7d' | '30d' | '90d' | 'custom'

// Status, repository, requirement, and design are lists: each is a disjunction
// the server evaluates — a task matches on any checked value — while distinct
// members intersect (req-operator-next-action AC-6.13). An empty list leaves
// that member inactive.
export interface TaskFilterState {
  query: string
  states: string[]
  // Plan state is a list of the four served values, matching any checked one
  // (component-web-task-surfaces invariant 59).
  planStates: string[]
  repositories: string[]
  // Updated is last activity: the task's newest event time, or its creation
  // time before any event, the server's `last_event_at` (AC-6.13).
  updated: UpdatedWindow
  updatedFrom: string
  updatedTo: string
  requirements: string[]
  designs: string[]
  // Assignee is single-valued, unlike the list members: a task has one
  // assignee, so a union of two people is a question nobody asks. Empty means
  // anyone, UNASSIGNED_ASSIGNEE selects tasks nobody holds, and any other
  // value is a workspace member's user ID or a Companion connection's ID, sent
  // as it is (req-task-lifecycle-and-queue AC-2.3; DEC-173(4)).
  assignee: string
}

// The server's sentinel for "nobody holds this", distinct from the empty
// default that leaves the member inactive (conveyor:internal/store/store.go).
export const UNASSIGNED_ASSIGNEE = 'unassigned'

export const emptyTaskFilter: TaskFilterState = {
  query: '',
  states: [],
  planStates: [],
  repositories: [],
  updated: 'any',
  updatedFrom: '',
  updatedTo: '',
  requirements: [],
  designs: [],
  assignee: '',
}
export const boardDefaultTaskFilter: TaskFilterState = { ...emptyTaskFilter, updated: '30d' }

const updatedWindowLabels: Record<UpdatedWindow, string> = {
  any: 'Any time',
  '7d': 'Last 7 days',
  '30d': 'Last month',
  '90d': 'Last quarter',
  custom: 'Custom range',
}
const presetDays: Record<string, number> = { '7d': 7, '30d': 30, '90d': 90 }

// Every list member repeats its query parameter (`state=a&state=b`), the
// spelling parseTaskFilter reads on the server.
export interface TaskFilterParams {
  [key: string]: string | string[] | undefined
  q?: string
  state?: string[]
  plan_state?: string[]
  repository?: string[]
  updated_from?: string
  updated_to?: string
  serves_requirement?: string[]
  governing_design?: string[]
  assignee?: string
}

function startOfLocalDay(date: Date): Date {
  return new Date(date.getFullYear(), date.getMonth(), date.getDate())
}
function localDayStartInstant(day: string, offsetDays = 0): string | undefined {
  const parts = /^(\d{4})-(\d{2})-(\d{2})$/.exec(day)
  if (!parts) return undefined
  return new Date(Number(parts[1]), Number(parts[2]) - 1, Number(parts[3]) + offsetDays).toISOString()
}
// The calendar and its presets speak local calendar days, the same unit the
// operator reads on the row; taskFilterParams turns them into instants.
function toLocalDay(date: Date): string {
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  return `${date.getFullYear()}-${month}-${day}`
}

export function taskFilterParams(filter: TaskFilterState): TaskFilterParams {
  const params: TaskFilterParams = {}
  if (filter.query.trim()) params.q = filter.query.trim()
  if (filter.states.length) params.state = filter.states
  if (filter.planStates.length) params.plan_state = filter.planStates
  if (filter.repositories.length) params.repository = filter.repositories
  if (filter.requirements.length) params.serves_requirement = filter.requirements
  if (filter.designs.length) params.governing_design = filter.designs
  if (filter.assignee) params.assignee = filter.assignee
  if (filter.updated === 'custom') {
    const from = localDayStartInstant(filter.updatedFrom)
    const to = localDayStartInstant(filter.updatedTo, 1)
    if (from) params.updated_from = from
    if (to) params.updated_to = to
  } else if (presetDays[filter.updated]) {
    const start = startOfLocalDay(new Date())
    start.setDate(start.getDate() - presetDays[filter.updated])
    params.updated_from = start.toISOString()
  }
  return params
}
export function taskFilterRangeError(filter: TaskFilterState): string {
  if (filter.updated !== 'custom') return ''
  const params = taskFilterParams(filter)
  return params.updated_from && params.updated_to && params.updated_from >= params.updated_to
    ? 'Choose an end date on or after the start date.'
    : ''
}

function storageKey(surface: string, workspace: string) {
  return `conveyor-task-filters:${surface}:${workspace}`
}
// Stored filters predate the list members — a saved `state: "running"` from the
// single-select era must come back as `states: ["running"]` rather than being
// dropped, so the operator's remembered narrowing survives the upgrade.
function storedList(modern: unknown, legacy: unknown): string[] | undefined {
  if (Array.isArray(modern)) return modern.filter((entry): entry is string => typeof entry === 'string')
  if (typeof legacy === 'string' && legacy) return [legacy]
  return undefined
}
function storedText(value: unknown): string | undefined {
  return typeof value === 'string' ? value : undefined
}
function readStoredFilter(key: string, fallback: TaskFilterState): TaskFilterState {
  try {
    const raw = localStorage.getItem(key)
    if (!raw) return fallback
    const stored = JSON.parse(raw) as Record<string, unknown>
    // Read the canonical Updated shape first, then migrate a saved Created
    // window from the previous release to the Updated window with the same
    // bounds. Other members are kept, and the next user change persists only
    // the canonical Updated shape.
    const savedWindow = storedText(stored.updated) ?? storedText(stored.created)
    return {
      query: storedText(stored.query) ?? fallback.query,
      states: storedList(stored.states, stored.state) ?? fallback.states,
      // A filter saved before the Plan state member has none, so the member
      // reads inactive (component-web-task-surfaces invariant 59).
      planStates: storedList(stored.planStates, undefined) ?? fallback.planStates,
      repositories: storedList(stored.repositories, stored.repository) ?? fallback.repositories,
      updated: savedWindow && savedWindow in updatedWindowLabels ? (savedWindow as UpdatedWindow) : fallback.updated,
      updatedFrom: storedText(stored.updatedFrom) ?? storedText(stored.createdFrom) ?? fallback.updatedFrom,
      updatedTo: storedText(stored.updatedTo) ?? storedText(stored.createdTo) ?? fallback.updatedTo,
      requirements: storedList(stored.requirements, stored.requirement) ?? fallback.requirements,
      designs: storedList(stored.designs, stored.design) ?? fallback.designs,
      assignee: storedText(stored.assignee) ?? fallback.assignee,
    }
  } catch {
    return fallback
  }
}
export function useTaskFilters(surface: 'board', fallback: TaskFilterState = emptyTaskFilter) {
  const { workspace } = useWorkspaceSelection()
  const key = storageKey(surface, workspace)
  const [filter, setFilter] = useState(() => readStoredFilter(key, fallback))
  useEffect(() => {
    setFilter(readStoredFilter(key, fallback))
  }, [key, fallback])
  const update = useCallback(
    (next: TaskFilterState) => {
      setFilter(next)
      try {
        localStorage.setItem(key, JSON.stringify(next))
      } catch {
        /* persistence is best effort */
      }
    },
    [key],
  )
  return [filter, update, fallback] as const
}

type Option = { id: string; title: string }

// The quick spans offered inside the custom range, mirroring the shortcut rows
// of a conventional analytics range picker. Each resolves to concrete local
// days so the operator sees exactly what was chosen in the From/To fields.
const rangePresets: { label: string; range: () => { from: string; to: string } }[] = [
  { label: 'Today', range: () => spanEndingToday(0) },
  { label: 'Yesterday', range: () => shiftedDay(1) },
  { label: 'Last 7 days', range: () => spanEndingToday(6) },
  { label: 'Last 14 days', range: () => spanEndingToday(13) },
  { label: 'Last 30 days', range: () => spanEndingToday(29) },
  { label: 'This month', range: () => monthSpan(0) },
  { label: 'Last month', range: () => monthSpan(-1) },
]
function spanEndingToday(daysBack: number) {
  const today = startOfLocalDay(new Date())
  const from = new Date(today)
  from.setDate(from.getDate() - daysBack)
  return { from: toLocalDay(from), to: toLocalDay(today) }
}
function shiftedDay(daysBack: number) {
  const day = startOfLocalDay(new Date())
  day.setDate(day.getDate() - daysBack)
  return { from: toLocalDay(day), to: toLocalDay(day) }
}
function monthSpan(offset: number) {
  const now = new Date()
  const first = new Date(now.getFullYear(), now.getMonth() + offset, 1)
  const last = offset === 0 ? startOfLocalDay(now) : new Date(now.getFullYear(), now.getMonth() + offset + 1, 0)
  return { from: toLocalDay(first), to: toLocalDay(last) }
}

const weekdayHeader = ['Su', 'Mo', 'Tu', 'We', 'Th', 'Fr', 'Sa']

// A single-month range calendar: pick a start day, then an end day; picking
// before the start restarts the range there. Kept dependency-free on purpose —
// the dashboard carries no date-picker library.
function RangeCalendar({
  from,
  to,
  onSelect,
}: {
  from: string
  to: string
  onSelect: (range: { from: string; to: string }) => void
}) {
  const anchor = localDayStartInstant(from) ? new Date(from) : new Date()
  const [month, setMonth] = useState(() => new Date(anchor.getFullYear(), anchor.getMonth(), 1))
  const monthLabel = month.toLocaleDateString(undefined, { month: 'long', year: 'numeric' })
  const firstWeekday = month.getDay()
  const daysInMonth = new Date(month.getFullYear(), month.getMonth() + 1, 0).getDate()
  const today = toLocalDay(new Date())
  const pick = (day: string) => {
    // A complete range restarts, an open range closes — unless the pick lands
    // before its own start, which restarts from the earlier day instead.
    if (!from || (from && to) || day < from) onSelect({ from: day, to: '' })
    else onSelect({ from, to: day })
  }
  const cells: (string | null)[] = [
    ...Array.from({ length: firstWeekday }, () => null),
    ...Array.from({ length: daysInMonth }, (_, index) =>
      toLocalDay(new Date(month.getFullYear(), month.getMonth(), index + 1)),
    ),
  ]
  return (
    <div>
      <div className="flex items-center justify-between px-1 pb-1">
        <button
          type="button"
          aria-label="Previous month"
          className="rounded p-1 text-muted hover:bg-raised hover:text-foreground"
          onClick={() => setMonth(new Date(month.getFullYear(), month.getMonth() - 1, 1))}
        >
          <ChevronLeft className="size-4" />
        </button>
        <span className="text-xs font-medium">{monthLabel}</span>
        <button
          type="button"
          aria-label="Next month"
          className="rounded p-1 text-muted hover:bg-raised hover:text-foreground"
          onClick={() => setMonth(new Date(month.getFullYear(), month.getMonth() + 1, 1))}
        >
          <ChevronRight className="size-4" />
        </button>
      </div>
      <div className="grid grid-cols-7 text-center text-[11px] text-faint">
        {weekdayHeader.map((day) => (
          <span key={day} className="py-1">
            {day}
          </span>
        ))}
      </div>
      <div className="grid grid-cols-7">
        {cells.map((day, index) =>
          day === null ? (
            <span key={`blank-${index}`} />
          ) : (
            <button
              key={day}
              type="button"
              aria-label={day}
              aria-pressed={day === from || day === to}
              className={`h-7 rounded text-[11px] tabular-nums transition-colors ${
                day === from || day === to
                  ? 'bg-primary-fill text-primary-foreground'
                  : from && to && day > from && day < to
                    ? 'bg-primary/15 text-foreground'
                    : `hover:bg-raised ${day === today ? 'font-semibold text-primary' : 'text-foreground'}`
              }`}
              onClick={() => pick(day)}
            >
              {Number(day.slice(-2))}
            </button>
          ),
        )}
      </div>
    </div>
  )
}

// The custom range editor: manual From/To fields, one-click preset spans, and
// the calendar — all writing the same two local days.
function CustomRangeEditor({ value, set }: { value: TaskFilterState; set: (patch: Partial<TaskFilterState>) => void }) {
  return (
    <div className="mt-2 border-t border-border px-2 pt-3">
      <div className="grid grid-cols-2 gap-2">
        <Input
          aria-label="Updated from"
          type="date"
          value={value.updatedFrom}
          onChange={(event) => set({ updatedFrom: event.target.value })}
          className="h-8 text-xs"
        />
        <Input
          aria-label="Updated to"
          type="date"
          value={value.updatedTo}
          onChange={(event) => set({ updatedTo: event.target.value })}
          className="h-8 text-xs"
        />
      </div>
      <div className="mt-2 flex flex-wrap gap-1.5">
        {rangePresets.map((preset) => {
          const span = preset.range()
          const active = value.updatedFrom === span.from && value.updatedTo === span.to
          return (
            <button
              key={preset.label}
              type="button"
              aria-pressed={active}
              className={`rounded-full border px-2 py-0.5 text-[11px] transition-colors ${
                active
                  ? 'border-primary bg-primary/15 text-primary'
                  : 'border-edge text-muted hover:bg-raised hover:text-foreground'
              }`}
              onClick={() => set({ updatedFrom: span.from, updatedTo: span.to })}
            >
              {preset.label}
            </button>
          )
        })}
      </div>
      <div className="mt-2">
        <RangeCalendar
          from={value.updatedFrom}
          to={value.updatedTo}
          onSelect={(range) => set({ updatedFrom: range.from, updatedTo: range.to })}
        />
      </div>
    </div>
  )
}

type FilterCategory = 'state' | 'planState' | 'repository' | 'updated' | 'requirement' | 'design' | 'assignee'

const filterCategoryIcons = {
  state: CircleDot,
  planState: ClipboardList,
  repository: GitBranch,
  updated: CalendarDays,
  requirement: Code2,
  design: SlidersHorizontal,
  assignee: UserRound,
} as const

const listCategoryKeys = {
  state: 'states',
  planState: 'planStates',
  repository: 'repositories',
  requirement: 'requirements',
  design: 'designs',
} as const

function FilterMenu({
  value,
  set,
  states,
  repos,
  requirements,
  designs,
  assignees,
  assigneeUnmatched,
  fallback,
  changed,
  activeCount,
  rangeError,
  iconOnly,
  onOpen,
}: {
  value: TaskFilterState
  set: (patch: Partial<TaskFilterState>) => void
  states: string[]
  repos: string[]
  requirements: Option[]
  designs: Option[]
  assignees: Option[]
  // An assignee value is active that no loaded option matches, such as a
  // saved or linked connection ID for a caller who cannot read connections.
  assigneeUnmatched: boolean
  fallback: TaskFilterState
  changed: boolean
  activeCount: number
  rangeError: string
  iconOnly: boolean
  // Called once for each closed-to-open action of the trigger.
  onOpen: () => void
}) {
  const [open, setOpen] = useState(false)
  const [category, setCategory] = useState<FilterCategory>('state')
  const [search, setSearch] = useState('')
  // The panel opens toward whichever side has room, so an edge-anchored panel
  // never slides under the navigation rail or past the viewport.
  const [align, setAlign] = useState<'left' | 'right'>('right')
  const ref = useRef<HTMLDivElement>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const close = (event: MouseEvent) => {
      if (!ref.current?.contains(event.target as Node)) setOpen(false)
    }
    document.addEventListener('mousedown', close)
    return () => document.removeEventListener('mousedown', close)
  }, [])
  useEffect(() => {
    if (!open) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return
      setOpen(false)
      ref.current?.querySelector('button')?.focus()
    }
    document.addEventListener('keydown', onKeyDown)
    return () => document.removeEventListener('keydown', onKeyDown)
  }, [open])
  const categories: { id: FilterCategory; label: string; active: boolean }[] = [
    { id: 'state', label: 'Status', active: value.states.length > 0 },
    { id: 'planState', label: 'Plan state', active: value.planStates.length > 0 },
    { id: 'repository', label: 'Repository', active: value.repositories.length > 0 },
    { id: 'updated', label: 'Updated', active: value.updated !== fallback.updated },
    { id: 'requirement', label: 'Requirement', active: value.requirements.length > 0 },
    { id: 'design', label: 'System Design', active: value.designs.length > 0 },
    { id: 'assignee', label: 'Assignee', active: value.assignee !== '' },
  ]
  const activeLabel = categories.find((item) => item.id === category)?.label ?? ''
  // The Updated member is a single window — overlapping spans have no union an
  // operator would ask for — so its rows check exclusively. Every other
  // category checks cumulatively and the menu stays open for the next check.
  // Updated and Assignee each hold one value; the rest are cumulative lists.
  const selected: string[] =
    category === 'updated'
      ? [value.updated]
      : category === 'assignee'
        ? value.assignee
          ? [value.assignee]
          : []
        : value[listCategoryKeys[category]]
  const options: Option[] =
    category === 'state'
      ? states.map((id) => ({ id, title: taskStateLabels[id] ?? id }))
      : category === 'planState'
        ? planStates.map((id) => ({ id, title: planStateLabels[id] }))
        : category === 'repository'
          ? repos.map((id) => ({ id, title: id }))
          : category === 'requirement'
            ? requirements
            : category === 'design'
              ? designs
              : category === 'assignee'
                ? assignees
                : (Object.keys(updatedWindowLabels) as UpdatedWindow[]).map((id) => ({
                    id,
                    title: updatedWindowLabels[id],
                  }))
  const filtered = options.filter((option) => option.title.toLowerCase().includes(search.toLowerCase()))
  const ValueIcon = filterCategoryIcons[category]
  const toggleSelection = (id: string) => {
    if (category === 'updated') {
      set({ updated: id as UpdatedWindow })
      return
    }
    // One assignee at a time: choosing the current one again clears it, which
    // is how the row returns to "anyone" without reaching for the Any option.
    if (category === 'assignee') {
      set({ assignee: value.assignee === id ? '' : id })
      return
    }
    const key = listCategoryKeys[category]
    const current = value[key]
    set({ [key]: current.includes(id) ? current.filter((entry) => entry !== id) : [...current, id] })
  }
  const clearCategory = () => {
    if (category === 'updated') set({ updated: fallback.updated, updatedFrom: '', updatedTo: '' })
    else if (category === 'assignee') set({ assignee: '' })
    else set({ [listCategoryKeys[category]]: [] })
  }
  // The panel hangs from its trigger, and the page body clips anything past its
  // edges, so a trigger near an edge would hide part of the panel. It stays
  // inside the page body, with a 16px gutter, once it can be measured. A
  // first or last change shows or hides the Reset control beside the trigger,
  // which moves the trigger, so the panel is measured again then; otherwise a
  // narrow page leaves it hanging past the edge.
  useLayoutEffect(() => {
    const panel = panelRef.current
    if (!open || !panel) return
    const page = panel.closest('main')?.getBoundingClientRect()
    const min = (page?.left ?? 0) + 16
    const max = (page?.right ?? window.innerWidth) - 16
    panel.style.transform = ''
    panel.style.maxWidth = `${Math.max(0, max - min)}px`
    const { left, right } = panel.getBoundingClientRect()
    const shift = left < min ? min - left : right > max ? max - right : 0
    if (shift !== 0) panel.style.transform = `translateX(${shift}px)`
  }, [open, align, changed])
  return (
    <div className="relative" ref={ref}>
      <Button
        type="button"
        variant={changed ? 'secondary' : 'outline'}
        size={iconOnly ? 'icon' : 'sm'}
        aria-label={iconOnly ? 'Filters' : 'Open filters'}
        title={iconOnly ? 'Filters' : undefined}
        aria-expanded={open}
        className={iconOnly ? 'relative' : undefined}
        onClick={() => {
          const anchor = ref.current?.getBoundingClientRect()
          if (anchor) setAlign(anchor.left + anchor.width / 2 < window.innerWidth / 2 ? 'left' : 'right')
          if (!open) onOpen()
          setOpen(!open)
        }}
      >
        <SlidersHorizontal />
        {!iconOnly && 'Filters'}
        {activeCount > 0 &&
          (iconOnly ? (
            // The icon trigger carries its count as a corner badge; the
            // accessible name stays "Filters" and the panel's category dots
            // say which categories narrow the list.
            <span
              data-testid="filter-count"
              aria-hidden="true"
              className="absolute -right-1.5 -top-1.5 grid h-4 min-w-4 place-items-center rounded-full bg-primary px-1 text-[11px] font-semibold leading-none text-primary-foreground"
            >
              {activeCount}
            </span>
          ) : (
            <span className="rounded-full bg-primary/15 px-1.5 text-[11px] text-primary">{activeCount}</span>
          ))}
      </Button>
      {open && (
        <div
          ref={panelRef}
          data-filter-panel
          className={`absolute z-30 mt-2 flex w-[min(42rem,calc(100vw-2rem))] overflow-hidden rounded-xl border border-border bg-surface shadow-2xl ${align === 'left' ? 'left-0' : 'right-0'}`}
        >
          <div className="w-36 shrink-0 border-r border-border p-2 sm:w-44">
            <div className="relative mb-2">
              <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-faint" />
              <Input
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder="Search filters"
                aria-label="Search filter categories"
                className="h-8 pl-7 text-xs"
              />
            </div>
            <div className="flex flex-col gap-0.5" role="tablist" aria-label="Filter categories">
              {categories.map((item) => {
                const Icon = filterCategoryIcons[item.id]
                return (
                  <button
                    key={item.id}
                    type="button"
                    role="tab"
                    aria-selected={category === item.id}
                    className="flex items-center justify-between rounded-md px-2.5 py-2 text-left text-xs hover:bg-raised aria-selected:bg-raised"
                    onClick={() => {
                      setCategory(item.id)
                      setSearch('')
                    }}
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <Icon className="size-3.5 shrink-0 text-muted" aria-hidden="true" />
                      <span className="truncate">{item.label}</span>
                    </span>
                    {item.active && <span className="size-1.5 rounded-full bg-primary" />}
                  </button>
                )
              })}
            </div>
          </div>
          <div className="min-w-0 flex-1 p-2">
            <div className="flex items-center justify-between px-2 pb-2">
              <p className="text-xs font-medium">{activeLabel}</p>
              <button
                type="button"
                className="text-[11px] text-muted hover:text-foreground"
                onClick={() => {
                  clearCategory()
                  setSearch('')
                }}
              >
                Clear
              </button>
            </div>
            <div className="relative mb-2">
              <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-faint" />
              <Input
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder={`Search ${activeLabel.toLowerCase()}`}
                aria-label={`Search ${activeLabel}`}
                className="h-8 pl-7 text-xs"
              />
            </div>
            {category === 'assignee' && assigneeUnmatched && (
              <p role="status" className="mb-2 px-2 text-xs text-muted">
                Assignee filter active
              </p>
            )}
            <div
              className="max-h-60 overflow-y-auto"
              role="listbox"
              aria-label={activeLabel}
              aria-multiselectable={category !== 'updated' && category !== 'assignee'}
            >
              {category !== 'updated' && (
                <button
                  type="button"
                  role="option"
                  aria-selected={selected.length === 0}
                  className="flex w-full items-center gap-2 rounded-md px-2 py-2 text-left text-xs hover:bg-raised aria-selected:bg-raised"
                  onClick={clearCategory}
                >
                  <span
                    className={`flex size-4 shrink-0 items-center justify-center rounded border ${selected.length === 0 ? 'border-primary bg-primary-fill text-primary-foreground' : 'border-muted'}`}
                  >
                    {selected.length === 0 && <Check className="size-3" aria-hidden="true" />}
                  </span>
                  <span className="truncate">Any {activeLabel.toLowerCase()}</span>
                </button>
              )}
              {filtered.map((option) => {
                const checked = selected.includes(option.id)
                return (
                  <button
                    key={option.id}
                    type="button"
                    role="option"
                    aria-selected={checked}
                    className="flex w-full items-center gap-2 rounded-md px-2 py-2 text-left text-xs hover:bg-raised aria-selected:bg-raised"
                    onClick={() => toggleSelection(option.id)}
                  >
                    <span
                      className={`flex size-4 shrink-0 items-center justify-center rounded border ${checked ? 'border-primary bg-primary-fill text-primary-foreground' : 'border-muted'}`}
                    >
                      {checked && <Check className="size-3" aria-hidden="true" />}
                    </span>
                    <ValueIcon className="hidden size-4 shrink-0 text-muted sm:block" aria-hidden="true" />
                    {/* An assignee wraps, so a connection's Companion mark stays
                        visible beside a long name. */}
                    <span className={category === 'assignee' ? 'min-w-0 break-words' : 'truncate'}>{option.title}</span>
                  </button>
                )
              })}
              {!filtered.length && <p className="px-2.5 py-3 text-xs text-muted">No matches found.</p>}
            </div>
            {category === 'updated' && value.updated === 'custom' && <CustomRangeEditor value={value} set={set} />}
            {rangeError && (
              <p className="mt-2 px-2 text-xs text-failure" role="alert">
                {rangeError}
              </p>
            )}
          </div>
        </div>
      )}
    </div>
  )
}

export function TaskFilters({
  value,
  onChange,
  fallback = emptyTaskFilter,
  className = '',
  iconOnly = false,
  selection = value,
}: {
  value: TaskFilterState
  onChange: (next: TaskFilterState) => void
  fallback?: TaskFilterState
  className?: string
  // The Board's toolbar shows the Filters trigger as an icon with a count
  // badge; every other surface keeps the labelled trigger.
  iconOnly?: boolean
  // The selection that decides which option lists load before the menu first
  // opens. The Board passes a filter arriving in the address here, so the
  // lists follow the filter that replaces the saved one.
  selection?: TaskFilterState
}) {
  const { workspace } = useWorkspaceSelection()
  const { data: workspaceInfo } = useWorkspace()
  const states = useMemo(() => Object.keys(taskStateLabels).sort(), [])
  const repos = useMemo(() => (workspaceInfo?.repos ?? []).map((entry) => entry.name).sort(), [workspaceInfo])
  // The requirement and System Design option lists load only once the menu
  // has opened on this mount, or while a selection in that list is active,
  // so the closed default Board reads neither. A list that loaded stays
  // enabled after the menu closes.
  const [menuOpened, setMenuOpened] = useState(false)
  const requirements = useQuery({
    queryKey: ['requirements', workspace],
    queryFn: () => fetchRequirements(workspace),
    enabled: Boolean(workspace) && (menuOpened || selection.requirements.length > 0),
    staleTime: 60_000,
  })
  const designs = useQuery({
    queryKey: ['system-designs', workspace],
    queryFn: () => fetchSystemDesigns(workspace),
    enabled: Boolean(workspace) && (menuOpened || selection.designs.length > 0),
    staleTime: 60_000,
  })
  // Co-members, never a user directory: this read is workspace-scoped and the
  // server answers it for any member (AC-3.2).
  const members = useWorkspaceMembers()
  // The assignable connections need set_assignee, so a caller without it
  // reads none and gets members alone. The read waits for the menu to open
  // or for an active assignee value, as the document lists do, and each later
  // open reads again, so a failed read can recover.
  const companionsActive = menuOpened || selection.assignee !== ''
  const companions = useAssignableCompanions(companionsActive)
  const requirementOptions = (requirements.data ?? [])
    .filter((item) => item.current_version != null)
    .map((item) => ({ id: item.requirement.id, title: item.requirement.title }))
  const designOptions = (designs.data ?? [])
    .filter((item) => item.current_version != null)
    .map((item) => ({ id: item.document.id, title: item.document.title }))
  // "Unassigned" is a choice of its own, not the absence of one: it selects the
  // tasks nobody holds, which the "Any assignee" default does not.
  const assigneeOptions: Option[] = [
    { id: UNASSIGNED_ASSIGNEE, title: 'Unassigned' },
    ...(members.data ?? []).map((member) => ({
      id: member.user_id,
      title: member.display_name || member.email || member.user_id,
    })),
    ...companions.companions.map((connection) => ({ id: connection.id, title: companionLabel(connection.name) })),
  ]
  // A value with no matching option stays active and is sent unchanged; the
  // menu says that a filter is active without guessing what the value names
  // or printing it. It waits until the option lists have settled.
  const assigneeUnmatched =
    value.assignee !== '' &&
    !members.isPending &&
    companions.status !== 'pending' &&
    !assigneeOptions.some((option) => option.id === value.assignee)
  const set = (patch: Partial<TaskFilterState>) => onChange({ ...value, ...patch })
  const rangeError = taskFilterRangeError(value)
  const changed = JSON.stringify(value) !== JSON.stringify(fallback)
  // One count per narrowed category, matching the dots on the category rail.
  const activeCount = [
    value.states.length > 0,
    value.planStates.length > 0,
    value.repositories.length > 0,
    value.updated !== fallback.updated,
    value.requirements.length > 0,
    value.designs.length > 0,
    value.assignee !== '',
  ].filter(Boolean).length
  return (
    <div className={`flex flex-wrap items-center gap-2 ${className}`}>
      <label
        className="relative min-w-0 flex-1 sm:w-56 sm:flex-none min-[88rem]:w-44"
        htmlFor={`task-filter-search-${workspace}`}
      >
        <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-faint" />
        <Input
          id={`task-filter-search-${workspace}`}
          aria-label="Search tasks"
          type="search"
          value={value.query}
          onChange={(event) => set({ query: event.target.value })}
          placeholder="Search tasks"
          className="pl-8 text-xs"
        />
      </label>
      <FilterMenu
        value={value}
        set={set}
        states={states}
        repos={repos}
        requirements={requirementOptions}
        designs={designOptions}
        assignees={assigneeOptions}
        assigneeUnmatched={assigneeUnmatched}
        fallback={fallback}
        changed={changed}
        activeCount={activeCount}
        rangeError={rangeError}
        iconOnly={iconOnly}
        onOpen={() => {
          // The first activation reads by enabling the query; an open after
          // that reads again. The hook reads nothing without set_assignee.
          if (companionsActive) companions.refresh()
          setMenuOpened(true)
        }}
      />
      {changed && (
        <Button variant="ghost" size="sm" aria-label="Reset filters" onClick={() => onChange(fallback)}>
          <X /> Reset
        </Button>
      )}
      {(requirements.isLoading || designs.isLoading) && (
        <p className="sr-only" role="status">
          Loading filter options
        </p>
      )}
    </div>
  )
}
