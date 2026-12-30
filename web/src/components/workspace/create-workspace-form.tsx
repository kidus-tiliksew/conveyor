import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useNavigate } from '@tanstack/react-router'
import { useState } from 'react'
import { createWorkspace, WorkspaceCreationDeniedError } from '../../lib/api'
import type { WorkspaceRecord } from '../../lib/types'
import { Button } from '../ui/button'
import { Input } from '../ui/input'

// The immutable workspace id (pattern [a-z0-9][a-z0-9-]{0,62}) is derived
// from the display name rather than asked for; config comes later through
// the Workspace page, not at creation time.
function slugify(name: string) {
  return name
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[\u0300-\u036f]/g, '')
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 63)
    .replace(/-+$/, '')
}

export function CreateWorkspaceForm({
  onCreated,
  onCancel,
}: {
  onCreated?: (created: WorkspaceRecord) => void
  onCancel?: () => void
}) {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = useState('')
  const id = slugify(name)
  const create = useMutation({
    mutationFn: () => createWorkspace({ id, name: name.trim() }),
    onSuccess: async (created) => {
      await queryClient.invalidateQueries({ queryKey: ['workspaces'] })
      // The list names the new workspace first, so its address opens at once.
      void navigate({ to: '/w/$workspaceId/start', params: { workspaceId: created.id } })
      onCreated?.(created)
    },
  })

  return (
    <div className="space-y-4">
      <label className="block" htmlFor="workspace-name">
        <span className="mb-1 block text-xs font-medium text-muted">Name</span>
        <Input
          id="workspace-name"
          autoFocus
          value={name}
          placeholder="Engineering"
          onChange={(event) => setName(event.target.value)}
        />
        <span className="mt-1 block text-xs text-faint">
          {id ? (
            <>
              ID <code className="font-mono">{id}</code> — used in URLs and the CLI. Repositories and routing are
              configured afterwards on the Workspace page.
            </>
          ) : (
            'Repositories and routing are configured afterwards on the Workspace page.'
          )}
        </span>
      </label>
      {create.error != null && (
        <p className="text-sm text-failure">
          {create.error instanceof WorkspaceCreationDeniedError ? create.error.message : String(create.error)}
        </p>
      )}
      <div className="flex items-center justify-end gap-2 border-t border-border pt-4">
        {onCancel && (
          <Button variant="secondary" onClick={onCancel}>
            Cancel
          </Button>
        )}
        <Button disabled={!id || !name.trim() || create.isPending} onClick={() => create.mutate()}>
          {create.isPending ? 'Creating…' : 'Create workspace'}
        </Button>
      </div>
    </div>
  )
}
