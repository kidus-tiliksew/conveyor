import { Link } from '@tanstack/react-router'
import { useId, useState } from 'react'
import { useWorkspace, useWorkspaceSelection } from '../../app-shell'
import { Button } from '../../ui/button'
import { Select } from '../../ui/input'
import type { Busy } from './unsaved'

/** Chooses one of the workspace's repositories, or says how to add the first one. */
export function RepositoryField({
  value,
  busy,
  action,
  onPick,
  onChoose,
}: {
  value: string
  busy: Busy
  action: string
  /** Hears each selection before it is saved. */
  onPick?: (repository: string) => void
  onChoose: (repository: string) => void
}) {
  const { workspace } = useWorkspaceSelection()
  const info = useWorkspace()
  const names = (info.data?.repos ?? []).map((repo) => repo.name)
  const id = useId()
  const [picked, setPicked] = useState<string>()
  const selected = picked ?? (names.includes(value) ? value : names.length === 1 ? names[0] : '')
  if (!info.data) {
    return (
      <div className="flex flex-wrap items-center gap-3 text-sm text-muted" role={info.isError ? 'alert' : undefined}>
        <p>{info.isError ? 'The repositories did not load.' : 'Loading repositories'}</p>
        {info.isError && (
          <Button variant="secondary" disabled={info.isFetching} onClick={() => void info.refetch()}>
            Try again
          </Button>
        )}
      </div>
    )
  }
  if (names.length === 0) {
    return (
      <div className="rounded-lg border border-attention/40 bg-attention-soft p-4 text-sm">
        <p>This workspace has no repository yet, and Build needs one for the new tasks.</p>
        <p className="mt-1 text-muted">
          Your saved draft stays. Open it again from Requirements after you add the repository.
        </p>
        <div className="mt-3 flex flex-wrap items-center gap-3">
          <Link
            to="/w/$workspaceId/workspace"
            params={{ workspaceId: workspace }}
            className="font-medium text-primary hover:underline"
          >
            Add a repository on the Workspace page
          </Link>
          <Button variant="secondary" size="sm" disabled={info.isFetching} onClick={() => void info.refetch()}>
            Check again
          </Button>
        </div>
      </div>
    )
  }
  return (
    <form
      className="flex flex-wrap items-end gap-2"
      onSubmit={(event) => {
        event.preventDefault()
        if (selected && !busy) onChoose(selected)
      }}
    >
      <div className="min-w-0 flex-1 basis-56">
        <label className="mb-1 block text-sm text-muted" htmlFor={id}>
          Repository
        </label>
        <Select
          id={id}
          value={selected}
          disabled={Boolean(busy)}
          onChange={(event) => {
            setPicked(event.target.value)
            onPick?.(event.target.value)
          }}
        >
          <option value="" disabled>
            Choose a repository
          </option>
          {names.map((name) => (
            <option key={name} value={name}>
              {name}
            </option>
          ))}
        </Select>
      </div>
      <Button type="submit" disabled={Boolean(busy) || !selected || selected === value}>
        {busy === 'saving' ? 'Saving' : action}
      </Button>
    </form>
  )
}
