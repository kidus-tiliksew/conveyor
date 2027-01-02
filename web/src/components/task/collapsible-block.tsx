import { ChevronDown, ChevronUp } from 'lucide-react'
import { type ReactNode, useId, useState } from 'react'
import { cn } from '../../lib/utils'
import { useCollapsibleContent } from './use-collapsible-content'

type CollapsibleBlockProps = {
  // The folded height in pixels. Text that would hide less than the hook's
  // minimum stays whole and gets no toggle.
  limit: number
  // `surface` lays a gradient over the text that ends on the opaque surface
  // behind it. `mask` fades the text itself, for a translucent surface where a
  // gradient to any one colour would show as a band.
  fade: 'surface' | 'mask'
  moreLabel: string
  lessLabel: string
  // An accessible name for the toggle when its visible words are not enough on
  // their own, such as several toggles in one panel.
  toggleName?: (expanded: boolean) => string
  toggleClassName: string
  iconClassName: string
  // One element: the hook measures the viewport's first child.
  children: ReactNode
}

// One folded region with its fade and toggle. The full content stays in the
// page while folded, so search, copy and screen readers still reach it. The
// open state lives in the component, so a data refresh keeps an open block
// open.
export function CollapsibleBlock({
  limit,
  fade,
  moreLabel,
  lessLabel,
  toggleName,
  toggleClassName,
  iconClassName,
  children,
}: CollapsibleBlockProps) {
  const [expanded, setExpanded] = useState(false)
  const collapse = useCollapsibleContent(limit, expanded)
  const viewportID = useId()
  const masked = fade === 'mask' && collapse.clamped
  // The mask fades over the same depth as the overlay would: a short fade for a
  // clean cut in a block margin, a longer one through a line of text.
  const maskImage = `linear-gradient(to bottom, #000 calc(100% - ${collapse.fadeClass === 'h-2' ? '0.5rem' : '2rem'}), transparent)`
  const viewportStyle = masked
    ? { ...collapse.viewportStyle, maskImage, WebkitMaskImage: maskImage }
    : collapse.viewportStyle

  return (
    <>
      <div className="relative min-w-0">
        <div id={viewportID} ref={collapse.viewportRef} style={viewportStyle} className="min-w-0">
          {children}
        </div>
        {fade === 'surface' && collapse.clamped && (
          <div
            aria-hidden="true"
            className={cn('spec-overflow-shadow pointer-events-none absolute inset-x-0 bottom-0', collapse.fadeClass)}
          />
        )}
      </div>
      {collapse.collapsible && (
        <button
          type="button"
          aria-controls={viewportID}
          aria-expanded={expanded}
          aria-label={toggleName?.(expanded)}
          className={toggleClassName}
          onClick={() => setExpanded((value) => !value)}
        >
          {expanded ? (
            <ChevronUp aria-hidden="true" className={iconClassName} />
          ) : (
            <ChevronDown aria-hidden="true" className={iconClassName} />
          )}
          {expanded ? lessLabel : moreLabel}
        </button>
      )}
    </>
  )
}
