import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useId, useState } from 'react'
import { setRequirementCategory, setSystemDesignCategory } from '../../lib/api'
import { errorMessage } from '../../lib/errors'
import { useWorkspaceSelection } from '../app-shell'
import { Button } from '../ui/button'
import { Input } from '../ui/input'

// Changes the category of one requirement or System Design from its canvas. A
// System Design always keeps a category, so only a requirement offers Clear.
export function DocumentCategoryControl({
  kind,
  id,
  category,
  suggestions,
}: {
  kind: 'requirement' | 'system_design'
  id: string
  category: string
  suggestions: string[]
}) {
  const { workspace } = useWorkspaceSelection()
  const client = useQueryClient()
  const inputId = useId()
  const listId = useId()
  // No draft means the field shows the saved category, also after a refetch.
  const [draft, setDraft] = useState<string | null>(null)
  const [missing, setMissing] = useState(false)
  const value = draft ?? category
  const required = kind === 'system_design'
  const change = useMutation({
    mutationFn: async (next: string) => {
      if (required) await setSystemDesignCategory(workspace, id, next)
      else await setRequirementCategory(workspace, id, next)
    },
    onSuccess: async () => {
      // The tree and the canvas read separate caches, so both refresh.
      await Promise.all(
        [
          [required ? 'system-designs' : 'requirements', workspace],
          [required ? 'system-design' : 'requirement', workspace, id],
          ['document-events', workspace, kind, id],
        ].map((queryKey) => client.invalidateQueries({ queryKey })),
      )
      setDraft(null)
    },
  })
  const error = missing
    ? 'A System Design document needs a category.'
    : change.error
      ? errorMessage(change.error, 'Could not change the category.')
      : undefined

  return (
    <form
      className="mt-3 flex flex-wrap items-center gap-2"
      onSubmit={(event) => {
        event.preventDefault()
        const next = value.trim()
        if (required && !next) setMissing(true)
        else change.mutate(next)
      }}
    >
      <label htmlFor={inputId} className="text-xs font-medium text-muted">
        Category
      </label>
      <div className="max-w-64 min-w-0 flex-1 basis-40">
        <Input
          id={inputId}
          list={listId}
          value={value}
          aria-invalid={error ? true : undefined}
          disabled={change.isPending}
          onChange={(event) => {
            setDraft(event.target.value)
            setMissing(false)
            change.reset()
          }}
        />
      </div>
      <datalist id={listId}>
        {suggestions.map((suggestion) => (
          <option key={suggestion} value={suggestion} />
        ))}
      </datalist>
      {/* The two actions wrap together on a narrow screen. */}
      <div className="flex items-center gap-2">
        <Button type="submit" variant="secondary" disabled={change.isPending || value.trim() === category}>
          {change.isPending ? 'Saving…' : 'Save'}
        </Button>
        {!required && category && (
          <Button type="button" variant="ghost" disabled={change.isPending} onClick={() => change.mutate('')}>
            Clear
          </Button>
        )}
      </div>
      {error && (
        <p role="alert" className="w-full text-xs text-failure">
          {error}
        </p>
      )}
    </form>
  )
}
