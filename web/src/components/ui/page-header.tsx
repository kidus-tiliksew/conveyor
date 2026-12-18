import type { ReactNode } from 'react'
import { cn } from '../../lib/utils'

// The one header every workspace page opens with: same minimum height, same
// title size, same left edge, so moving between pages never shifts the frame.
//
// A `description` is always shown, once. Below the xl breakpoint the title
// block takes the full row: the title and badge stay together, the
// description wraps beneath them, and the actions take the next row. From xl
// the description sits inline after the title and wraps, never truncates,
// when the actions need room. A header without a description keeps the layout
// below.
//
// `status` is an optional strip that sits before the actions: on a row of its
// own under the title and the actions on a narrow screen, and between them
// from the lg breakpoint. It scrolls sideways inside itself, so the page never
// does. A header without it keeps the layout above (component-crates
// invariant 33).
export function PageHeader({
  title,
  description,
  badge,
  status,
  children,
  className,
}: {
  title: ReactNode
  description?: ReactNode
  badge?: ReactNode
  status?: ReactNode
  children?: ReactNode
  className?: string
}) {
  const described = Boolean(description)
  return (
    <header
      className={cn(
        'flex min-h-[52px] shrink-0 flex-wrap items-center gap-x-4 gap-y-2 border-b border-border px-4 py-2.5 lg:px-6',
        status != null && 'lg:flex-nowrap',
        className,
      )}
    >
      <div
        className={cn(
          'flex min-w-0 items-baseline gap-2.5',
          // With a strip, the title takes what the actions leave on the first
          // row and truncates, so the actions never wrap under it.
          status != null && 'flex-1 basis-0 lg:max-w-[40%] lg:flex-none lg:basis-auto',
          described && 'flex-wrap gap-y-0.5 max-xl:basis-full xl:flex-1 xl:basis-0 xl:flex-nowrap',
        )}
      >
        <h1 className={cn('text-base font-semibold tracking-tight', status != null && 'min-w-0')}>{title}</h1>
        {badge}
        {described && (
          <p data-page-header-description className="min-w-0 text-sm text-faint wrap-anywhere max-xl:basis-full">
            {description}
          </p>
        )}
      </div>
      {status != null && (
        <div data-page-header-status className="order-last min-w-0 basis-full lg:order-none lg:flex-1 lg:basis-0">
          {status}
        </div>
      )}
      {children && (
        <div className={cn('ml-auto flex flex-wrap items-center gap-2', status != null && 'shrink-0')}>{children}</div>
      )}
    </header>
  )
}
