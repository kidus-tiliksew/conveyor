import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, useId, useRef, useState } from 'react'
import { createRequirement, fetchRequirement, proposeRequirementVersion } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import type { Requirement, RequirementVersion } from '../../lib/types'
import { useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { Dialog } from '../ui/dialog'
import { Input, Select, Textarea } from '../ui/input'
import { RequirementEditImpactPreview } from './requirement-edit-impact'
import { ParentReference, requirementListQuery } from './requirement-placement'
import { requirementParentChoices } from './requirement-tree'

// An edit and a move keep the confirmed version that the person had on screen.
// A later read of the page never replaces it under an open form.
interface RevisionBase {
  requirement: Requirement
  version: RequirementVersion
  pending: number[]
}

export type RequirementProposal =
  | { kind: 'create'; parentId?: string }
  | ({ kind: 'edit' } & RevisionBase)
  | ({ kind: 'move' } & RevisionBase)

export interface ProposedRequirement {
  id: string
  version: number
}

/** The forms that propose a requirement change. None of them confirms it. */
export function RequirementProposalDialog({
  proposal,
  ...props
}: {
  proposal: RequirementProposal
  onClose: () => void
  onProposed: (proposed: ProposedRequirement) => void
}) {
  if (proposal.kind === 'create') return <CreateForm parentId={proposal.parentId} {...props} />
  return proposal.kind === 'edit' ? <EditForm base={proposal} {...props} /> : <MoveForm base={proposal} {...props} />
}

interface FormProps {
  onClose: () => void
  onProposed: (proposed: ProposedRequirement) => void
}

function useProposal(send: () => Promise<ProposedRequirement>, onProposed: FormProps['onProposed']) {
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  // State alone would let a second click in before React renders again.
  const running = useRef(false)
  const mutation = useMutation({
    mutationFn: send,
    // The page can only open the new version once its reads hold it.
    onSettled: () =>
      Promise.all(
        [
          'requirements',
          'requirement',
          'requirement-versions',
          'document-events',
          'pending-proposals',
          'activity',
          'next-actions',
        ].map((key) => client.invalidateQueries({ queryKey: [key, workspace] })),
      ),
  })
  return {
    pending: mutation.isPending,
    error: mutation.error ? errorMessage(mutation.error, 'Could not send this proposal.') : undefined,
    submit: () => {
      if (running.current) return
      running.current = true
      mutation.mutate(undefined, {
        onSuccess: onProposed,
        onSettled: () => {
          running.current = false
        },
      })
    },
  }
}

// The form shows one confirmed version. If another one took its place, sending
// the old text could undo it, so the person must review the new version first.
async function requireUnchanged(workspace: string, { requirement, version }: RevisionBase) {
  const latest = await fetchRequirement(requirement.id, workspace)
  if (latest.requirement.archived)
    throw new Error('This requirement is archived now, so nothing was sent. Close this form.')
  if (latest.current_version?.version !== version.version)
    throw new Error(
      'This requirement changed after you opened this form, so nothing was sent. Close the form and review the current version first.',
    )
}

function requirementId(title: string) {
  const slug = title
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .slice(0, 76)
    .replace(/^-+|-+$/g, '')
  return slug && `req-${slug}`
}

// The blank values make the server refuse a template that nobody filled in.
function storyTemplate(title: string) {
  return `# ${title}



\`\`\`conveyor:requirements
- id: REQ-1
  statement: ""
  user_story:
    as_a: ""
    i_want: ""
    so_that: ""
  acceptance_criteria:
    - id: AC-1.1
      statement: ""
\`\`\`
`
}

function CreateForm({ parentId = '', onClose, onProposed }: FormProps & { parentId?: string }) {
  const { workspace } = useWorkspaceSelection()
  const [title, setTitle] = useState('')
  const [chosenId, setChosenId] = useState<string>()
  const [parent, setParent] = useState(parentId)
  const [content, setContent] = useState(() => storyTemplate(''))
  const field = useId()
  const id = chosenId ?? requirementId(title)
  const parents = useParentChoices(parent)
  const proposal = useProposal(async () => {
    const created = await createRequirement(workspace, {
      id: id.trim(),
      title: title.trim(),
      content,
      parent_id: parent || undefined,
    })
    return { id: created.requirement.id, version: created.version.version }
  }, onProposed)
  return (
    <ProposalForm
      title="Create requirement"
      description="This sends a proposal. The requirement takes effect when an authorized person confirms it."
      action="Propose requirement"
      disabled={!title.trim() || !id.trim() || !content.trim() || !parents.sendable}
      proposal={proposal}
      onClose={onClose}
    >
      <Field label="Title" htmlFor={`${field}-title`}>
        <Input
          id={`${field}-title`}
          required
          value={title}
          disabled={proposal.pending}
          onChange={(event) => {
            const next = event.target.value
            setTitle(next)
            // The heading names the document when a person confirms it.
            setContent((current) => current.replace(/^#(?: .*)?(?=\n|$)/, () => `# ${next}`))
          }}
        />
      </Field>
      <Field label="Permanent ID" htmlFor={`${field}-id`} hint="You cannot change the ID later.">
        <Input
          id={`${field}-id`}
          required
          pattern="req-[a-z0-9]+(-[a-z0-9]+)*"
          title="Start with req- and use lowercase letters, digits, and single hyphens."
          className="font-mono"
          value={id}
          disabled={proposal.pending}
          onChange={(event) => setChosenId(event.target.value)}
        />
      </Field>
      <Field label="Parent" htmlFor={`${field}-parent`}>
        <ParentSelect
          id={`${field}-parent`}
          value={parent}
          onChange={setParent}
          disabled={proposal.pending}
          parents={parents}
          top
        />
      </Field>
      <Field
        label="Text"
        htmlFor={`${field}-content`}
        hint="Say why it matters below the title. Then fill in each pair of quotes: one statement, one user story, and at least one acceptance criterion."
      >
        <ContentInput
          id={`${field}-content`}
          value={content}
          onChange={setContent}
          readOnly={proposal.pending}
          className="min-h-72"
        />
      </Field>
    </ProposalForm>
  )
}

function EditForm({ base, onClose, onProposed }: FormProps & { base: RevisionBase }) {
  const { workspace } = useWorkspaceSelection()
  const [content, setContent] = useState(base.version.content)
  const field = useId()
  const proposal = useProposal(async () => {
    await requireUnchanged(workspace, base)
    const proposed = await proposeRequirementVersion(workspace, base.requirement.id, content)
    return { id: base.requirement.id, version: proposed.version }
  }, onProposed)
  return (
    <ProposalForm
      title={`Edit ${base.requirement.title}`}
      description={`This proposes a new version from confirmed version ${base.version.version}. The confirmed text stays until an authorized person confirms the change.`}
      action="Propose edit"
      disabled={!content.trim() || content === base.version.content}
      proposal={proposal}
      onClose={onClose}
    >
      <PendingNote base={base} />
      <Field
        label="Text"
        htmlFor={field}
        hint="Keep the ID of each statement and criterion. Other documents and tasks cite them."
      >
        <ContentInput
          id={field}
          value={content}
          onChange={setContent}
          readOnly={proposal.pending}
          className="min-h-96"
        />
      </Field>
      {/* The proposal can go without it: the person who confirms sees it again. */}
      {content !== base.version.content && (
        <RequirementEditImpactPreview
          edit={{ workspace, id: base.requirement.id, base: base.version.version, candidate: { draft: { content } } }}
        />
      )}
    </ProposalForm>
  )
}

// A select needs a value for "nothing chosen" that no parent can have, because
// the empty value means the top level.
const unchosen = ' '

function MoveForm({ base, onClose, onProposed }: FormProps & { base: RevisionBase }) {
  const { workspace } = useWorkspaceSelection()
  const [parent, setParent] = useState(unchosen)
  const field = useId()
  const current = base.version.parent_id ?? ''
  const parents = useParentChoices(parent, base.requirement.id, current)
  const proposal = useProposal(async () => {
    await requireUnchanged(workspace, base)
    const proposed = await proposeRequirementVersion(workspace, base.requirement.id, base.version.content, {
      parent_id: parent,
    })
    return { id: base.requirement.id, version: proposed.version }
  }, onProposed)
  return (
    <ProposalForm
      title={`Move ${base.requirement.title}`}
      description="This proposes a new parent. The ID, the text, and the citations stay the same, and the children move too. The tree changes when an authorized person confirms the move."
      action="Propose move"
      disabled={!parents.sendable}
      proposal={proposal}
      onClose={onClose}
    >
      <PendingNote base={base} />
      <p className="text-sm">
        <span className="text-muted">Current parent: </span>
        <ParentReference id={current} />
      </p>
      <Field label="New parent" htmlFor={field}>
        <ParentSelect
          id={field}
          value={parent}
          onChange={setParent}
          disabled={proposal.pending}
          parents={parents}
          top={current !== ''}
          placeholder
        />
      </Field>
    </ProposalForm>
  )
}

/**
 * The parents a form offers, and whether the selected one is among them. The
 * list can still load, and a refresh can take the selected parent out of it.
 */
function useParentChoices(selected: string, movingId?: string, currentParent?: string) {
  const { workspace } = useWorkspaceSelection()
  const { data, error } = useQuery(requirementListQuery(workspace))
  const choices = requirementParentChoices(data ?? [], movingId).filter((item) => item.requirement.id !== currentParent)
  const missing = selected !== '' && !choices.some((item) => item.requirement.id === selected)
  const title = data?.find((item) => item.requirement.id === selected)?.requirement.title
  return {
    choices,
    // The select would show its first option for a value that it does not hold,
    // while the form still sends the value.
    missing:
      missing && selected !== unchosen
        ? `${title ? `${title} · ` : ''}${selected} (${data ? 'unavailable' : error ? 'not loaded' : 'loading…'})`
        : undefined,
    note:
      !data && error
        ? 'Could not load the requirements. Close the form and refresh the page.'
        : missing && selected !== unchosen
          ? data
            ? 'This parent is no longer available. Choose another one.'
            : 'You can send the proposal when the requirements have loaded.'
          : undefined,
    sendable: !missing,
  }
}

function ParentSelect({
  id,
  value,
  onChange,
  disabled,
  parents,
  top,
  placeholder = false,
}: {
  id: string
  value: string
  onChange: (parent: string) => void
  disabled: boolean
  parents: ReturnType<typeof useParentChoices>
  top: boolean
  placeholder?: boolean
}) {
  return (
    <>
      <Select
        id={id}
        value={value}
        disabled={disabled}
        aria-describedby={`${id}-note`}
        onChange={(event) => onChange(event.target.value)}
      >
        {placeholder && (
          <option value={unchosen} disabled>
            Choose a new parent
          </option>
        )}
        {parents.missing && (
          <option value={value} disabled>
            {parents.missing}
          </option>
        )}
        {top && <option value="">Top level</option>}
        {parents.choices.map(({ requirement }) => (
          <option key={requirement.id} value={requirement.id}>
            {requirement.title} · {requirement.id}
          </option>
        ))}
      </Select>
      <p id={`${id}-note`} role="status" className="text-xs leading-5 text-muted">
        {parents.note}
      </p>
    </>
  )
}

function PendingNote({ base }: { base: RevisionBase }) {
  if (base.pending.length === 0) return null
  const one = base.pending.length === 1
  return (
    <p className="rounded-md bg-attention-soft px-3 py-2 text-sm">
      {one ? 'Version' : 'Versions'} {base.pending.join(', ')} already {one ? 'waits' : 'wait'} for a decision. This
      proposal starts from confirmed version {base.version.version} and leaves out those changes.
    </p>
  )
}

function ContentInput({
  onChange,
  className = '',
  ...props
}: {
  id: string
  value: string
  onChange: (content: string) => void
  readOnly: boolean
  className?: string
}) {
  return (
    <Textarea
      {...props}
      required
      spellCheck
      className={`font-mono ${className}`}
      onChange={(event) => onChange(event.target.value)}
    />
  )
}

function Field({
  label,
  htmlFor,
  hint,
  children,
}: {
  label: string
  htmlFor: string
  hint?: string
  children: ReactNode
}) {
  return (
    <div className="space-y-1.5">
      <label htmlFor={htmlFor} className="block text-sm font-medium">
        {label}
      </label>
      {hint && <p className="text-xs leading-5 text-muted">{hint}</p>}
      {children}
    </div>
  )
}

function ProposalForm({
  title,
  description,
  action,
  disabled,
  proposal,
  onClose,
  children,
}: {
  title: string
  description: string
  action: string
  disabled: boolean
  proposal: ReturnType<typeof useProposal>
  onClose: () => void
  children: ReactNode
}) {
  const close = () => !proposal.pending && onClose()
  return (
    <Dialog label={title} className="max-w-2xl" onClose={close}>
      <div className="border-b border-border px-5 py-4">
        <h2 className="break-words font-semibold">{title}</h2>
        <p className="mt-1 text-sm leading-6 text-muted">{description}</p>
      </div>
      <form
        className="space-y-4 p-5"
        onSubmit={(event) => {
          event.preventDefault()
          if (!disabled) proposal.submit()
        }}
      >
        {children}
        <div className="sticky bottom-0 -mx-5 -mb-5 space-y-3 border-t border-border bg-background px-5 py-3">
          {proposal.error && !proposal.pending && (
            <p role="alert" className="break-words rounded-md bg-failure-soft px-3 py-2 text-sm text-failure">
              {proposal.error}
            </p>
          )}
          <div className="flex justify-end gap-2">
            <Button type="button" variant="secondary" disabled={proposal.pending} onClick={close}>
              Cancel
            </Button>
            <Button type="submit" disabled={disabled || proposal.pending}>
              {proposal.pending ? 'Sending…' : action}
            </Button>
          </div>
        </div>
      </form>
    </Dialog>
  )
}
