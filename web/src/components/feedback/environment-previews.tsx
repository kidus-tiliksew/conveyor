import { ExternalLink } from 'lucide-react'
import { safePreviewURL } from '../../lib/preview-url'
import type { EnvironmentPreview } from '../../lib/types'
import { cn } from '../../lib/utils'

/**
 * One preview link that a person opens on purpose. The page never fetches or
 * embeds the address, and the new page learns nothing about this one. A link
 * that fails the check shows no part of its text.
 */
export function PreviewLink({ name, url, className }: { name: string; url: unknown; className?: string }) {
  const safe = safePreviewURL(url)
  if (!safe) return null
  return (
    <a
      href={safe}
      target="_blank"
      rel="noopener noreferrer"
      referrerPolicy="no-referrer"
      data-preview-link
      aria-label={`Open the preview link of ${name} in a new tab: ${safe}`}
      className={cn(
        'inline-flex min-w-0 items-start gap-1 rounded-sm text-primary hover:underline focus-visible:outline-2 focus-visible:outline-primary',
        className,
      )}
    >
      <bdi className="min-w-0 [overflow-wrap:anywhere]">{safe}</bdi>
      <ExternalLink aria-hidden className="mt-0.5 size-3.5 shrink-0" />
    </a>
  )
}

/**
 * The preview links that a task, crate, or verification read serves. The server
 * decides which environments are relevant. The section states that a link says
 * nothing about what is live, and it is left out when there is no safe link.
 */
export function EnvironmentPreviews({
  previews,
  className,
}: {
  previews: EnvironmentPreview[] | null | undefined
  className?: string
}) {
  const shown = (previews ?? []).filter((preview) => safePreviewURL(preview.preview_url) !== '')
  if (shown.length === 0) return null
  return (
    <section aria-label="Preview links" data-environment-previews className={className}>
      <h3 className="text-[11px] font-medium uppercase tracking-wide text-faint">Preview links</h3>
      <ul className="mt-1.5 divide-y divide-border rounded-md border border-border">
        {shown.map((preview) => (
          <li
            key={preview.id}
            data-environment-preview={preview.id}
            className="flex min-w-0 flex-wrap items-baseline gap-x-3 gap-y-0.5 px-3 py-2 text-sm"
          >
            <bdi className="min-w-0 font-medium [overflow-wrap:anywhere]">{preview.name}</bdi>
            <PreviewLink name={preview.name} url={preview.preview_url} />
          </li>
        ))}
      </ul>
      <p className="mt-1 text-xs text-muted">A preview link does not show that a change is live there.</p>
    </section>
  )
}
