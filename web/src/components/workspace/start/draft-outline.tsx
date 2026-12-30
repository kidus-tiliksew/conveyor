import { Pencil, Plus, Trash2 } from 'lucide-react'
import { Fragment, useState } from 'react'
import {
  freshId,
  interviewLine,
  maxRequirementDepth,
  type RequirementNode,
  replaceDecision,
  replaceRequirement,
  requirementNodes,
} from '../../../lib/interview'
import type { InterviewRecord, InterviewRequirement, InterviewState } from '../../../lib/types'
import { Button } from '../../ui/button'
import { DecisionEditor, NotesEditor, RequirementEditor } from './item-editors'
import { type Removal, RemovalDialog } from './removal-dialog'
import type { Busy } from './unsaved'

/** The one open form of the outline. A second form cannot open, so no typed text is lost to it. */
export type Editing =
  | { kind: 'requirement' | 'decision'; id: string }
  | { kind: 'new'; parentId: string | null }
  | { kind: 'notes' }

/** The growing draft beside each question: what must stay, requirements, decisions, and open topics. */
export function DraftOutline({
  record,
  busy,
  editing,
  onEdit,
  onSave,
  onRevisit,
}: {
  record: InterviewRecord | undefined
  busy: Busy
  editing: Editing | undefined
  onEdit: (editing: Editing | undefined) => void
  /** Resolves to true when the server acknowledged the change. */
  onSave: (next: InterviewState, label: string, text: string) => Promise<boolean>
  onRevisit: (questionId: string) => void
}) {
  const [removal, setRemoval] = useState<Removal>()
  const state = record?.state
  if (!record || !state) {
    return (
      <p className="rounded-lg border border-dashed border-edge p-6 text-sm text-muted">
        Your requirements appear here as you answer. You can change or remove each one.
      </p>
    )
  }
  const locked = Boolean(busy) || editing !== undefined
  const commit = async (next: InterviewState, label: string, text: string) => {
    if (await onSave(next, label, text)) onEdit(undefined)
  }
  const saveRequirement = (item: InterviewRequirement, text: string, isNew: boolean) =>
    void commit(
      isNew ? { ...state, requirements: [...state.requirements, item] } : replaceRequirement(state, item),
      isNew ? 'New requirement' : 'Requirement',
      text,
    )

  const newRequirement = (parentId: string | null) => (
    <RequirementEditor
      state={state}
      item={{ id: freshId(state, 'dash-item'), parent_id: parentId, text: '', acceptance_criteria: [] }}
      isNew
      busy={busy}
      onSave={(item, text) => saveRequirement(item, text, true)}
      onCancel={() => onEdit(undefined)}
    />
  )

  const renderNodes = (nodes: RequirementNode[]) => (
    <ul className="space-y-2">
      {nodes.map(({ item, depth, children }) => {
        const line = interviewLine(item.text)
        const adding = editing?.kind === 'new' && editing.parentId === item.id
        return (
          <li key={item.id} data-requirement={item.id}>
            {editing?.kind === 'requirement' && editing.id === item.id ? (
              <RequirementEditor
                state={state}
                item={item}
                isNew={false}
                busy={busy}
                onSave={(next, text) => saveRequirement(next, text, false)}
                onCancel={() => onEdit(undefined)}
              />
            ) : (
              <article className="rounded-lg border border-border bg-card px-4 py-3 shadow-xs">
                <div className="flex items-start gap-1">
                  <p className="min-w-0 flex-1 pt-1 text-sm font-medium whitespace-pre-wrap wrap-anywhere">
                    {item.text}
                  </p>
                  <div className="-mr-2 flex shrink-0">
                    <Button
                      variant="ghost"
                      size="icon"
                      disabled={locked}
                      aria-label={`Edit: ${line}`}
                      onClick={() => onEdit({ kind: 'requirement', id: item.id })}
                    >
                      <Pencil />
                    </Button>
                    {depth < maxRequirementDepth && (
                      <Button
                        variant="ghost"
                        size="icon"
                        disabled={locked}
                        aria-label={`Add a requirement below: ${line}`}
                        onClick={() => onEdit({ kind: 'new', parentId: item.id })}
                      >
                        <Plus />
                      </Button>
                    )}
                    <Button
                      variant="ghost"
                      size="icon"
                      disabled={locked}
                      aria-label={`Remove: ${line}`}
                      onClick={() => setRemoval({ kind: 'requirement', id: item.id })}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </div>
                {item.acceptance_criteria.length > 0 && (
                  <ul className="mt-2 space-y-1.5 border-t border-border pt-2 text-sm text-muted">
                    {item.acceptance_criteria.map((check) => (
                      <li key={check.id} className="whitespace-pre-wrap wrap-anywhere">
                        {check.text}
                      </li>
                    ))}
                  </ul>
                )}
              </article>
            )}
            {(children.length > 0 || adding) && (
              // A deep tree stops moving to the right, so its text keeps room on a phone.
              <div
                className={depth < 5 ? 'mt-2 ml-2 border-l border-edge pl-3 sm:ml-4' : 'mt-2 border-l border-edge pl-1'}
              >
                {children.length > 0 && renderNodes(children)}
                {adding && <div className="mt-2">{newRequirement(item.id)}</div>}
              </div>
            )}
          </li>
        )
      })}
    </ul>
  )

  const texts = new Map(state.requirements.map((item) => [item.id, interviewLine(item.text)]))
  const notesOpen = editing?.kind === 'notes'
  return (
    <div className="space-y-6">
      {(state.project_kind === 'existing' || state.preservation_notes.length > 0) && (
        <section aria-label="What must stay">
          <div className="mb-2 flex min-h-8 items-center justify-between gap-2">
            <h3 className="text-sm font-semibold">What must stay</h3>
            {!notesOpen && (
              <Button variant="ghost" size="sm" disabled={locked} onClick={() => onEdit({ kind: 'notes' })}>
                Edit
              </Button>
            )}
          </div>
          {notesOpen ? (
            <NotesEditor
              notes={state.preservation_notes}
              busy={busy}
              onSave={(notes, text) => void commit({ ...state, preservation_notes: notes }, 'What must stay', text)}
              onCancel={() => onEdit(undefined)}
            />
          ) : state.preservation_notes.length > 0 ? (
            <ul className="list-disc space-y-1 pl-5 text-sm">
              {state.preservation_notes.map((note, index) => (
                <li key={index} className="wrap-anywhere">
                  {note}
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-sm text-muted">Nothing is listed yet.</p>
          )}
        </section>
      )}

      <section aria-label="Requirements">
        <div className="mb-2 flex min-h-8 items-center justify-between gap-2">
          <h3 className="text-sm font-semibold">Requirements</h3>
          <Button variant="ghost" size="sm" disabled={locked} onClick={() => onEdit({ kind: 'new', parentId: null })}>
            <Plus /> Add requirement
          </Button>
        </div>
        {state.requirements.length > 0
          ? renderNodes(requirementNodes(state.requirements))
          : editing?.kind !== 'new' && <p className="text-sm text-muted">Nothing is written down yet.</p>}
        {editing?.kind === 'new' && editing.parentId === null && <div className="mt-2">{newRequirement(null)}</div>}
      </section>

      {state.decisions.length > 0 && (
        <section aria-label="Proposed decisions">
          <h3 className="mb-2 text-sm font-semibold">Proposed decisions</h3>
          <ul className="space-y-2">
            {state.decisions.map((item) => (
              <li key={item.id} data-decision={item.id}>
                {editing?.kind === 'decision' && editing.id === item.id ? (
                  <DecisionEditor
                    state={state}
                    item={item}
                    busy={busy}
                    onSave={(next, text) => void commit(replaceDecision(state, next), 'Proposed decision', text)}
                    onCancel={() => onEdit(undefined)}
                  />
                ) : (
                  <article className="rounded-lg border border-border bg-card px-4 py-3 shadow-xs">
                    <div className="flex items-start gap-1">
                      <p className="min-w-0 flex-1 pt-1 text-sm font-medium whitespace-pre-wrap wrap-anywhere">
                        {item.statement}
                      </p>
                      <div className="-mr-2 flex shrink-0">
                        <Button
                          variant="ghost"
                          size="icon"
                          disabled={locked}
                          aria-label={`Edit decision: ${interviewLine(item.statement)}`}
                          onClick={() => onEdit({ kind: 'decision', id: item.id })}
                        >
                          <Pencil />
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon"
                          disabled={locked}
                          aria-label={`Remove decision: ${interviewLine(item.statement)}`}
                          onClick={() => setRemoval({ kind: 'decision', id: item.id })}
                        >
                          <Trash2 />
                        </Button>
                      </div>
                    </div>
                    <dl className="mt-1 space-y-1.5 text-sm text-muted">
                      {(
                        [
                          ['Why', item.rationale],
                          ['Stored data', item.storage_notes],
                          ['Outside services', item.dependency_notes],
                          ['Serves', item.requirement_ids.map((id) => texts.get(id) ?? id).join('; ')],
                        ] as const
                      )
                        .filter(([, text]) => text.trim())
                        .map(([label, text]) => (
                          <Fragment key={label}>
                            <dt className="text-xs font-medium text-foreground">{label}</dt>
                            <dd className="whitespace-pre-wrap wrap-anywhere">{text}</dd>
                          </Fragment>
                        ))}
                    </dl>
                  </article>
                )}
              </li>
            ))}
          </ul>
        </section>
      )}

      {record.undecided_topics.length > 0 && (
        <section aria-label="Not decided yet">
          <h3 className="mb-1 text-sm font-semibold">Not decided yet</h3>
          <ul className="divide-y divide-border">
            {record.undecided_topics.map((topic) => (
              <li key={topic.question_id} className="flex items-center justify-between gap-3 py-1.5 text-sm">
                <span className="min-w-0 wrap-anywhere">{topic.topic}</span>
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={Boolean(busy)}
                  aria-label={`Answer now: ${topic.topic}`}
                  onClick={() => onRevisit(topic.question_id)}
                >
                  Answer now
                </Button>
              </li>
            ))}
          </ul>
        </section>
      )}

      {removal && (
        <RemovalDialog
          state={state}
          removal={removal}
          busy={busy}
          onRemove={async (next, text) => {
            // A refusal shows on the page, so the dialog closes after either answer.
            await onSave(next, 'Removal', text)
            setRemoval(undefined)
          }}
          onClose={() => setRemoval(undefined)}
        />
      )}
    </div>
  )
}
