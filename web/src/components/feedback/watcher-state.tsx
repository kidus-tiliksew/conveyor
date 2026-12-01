import { Radio, RadioTower } from 'lucide-react'
import { absoluteTime, cn, relativeTime } from '../../lib/utils'

function SignalTime({ value }: { value: string }) {
  return (
    <time dateTime={value} title={absoluteTime(value)}>
      {relativeTime(value)}
    </time>
  )
}

// Whether a watcher is listening for an environment, as the server serves it
// (component-production-feedback invariants 13, 21, and 22;
// req-production-feedback AC-2.2, AC-2.3). The dashboard computes nothing:
// it prints the served `listening` flag and the served last signal time.
// `compact` is the crate line's short phrase without an icon. Every other
// caller keeps the full sentences.
export function WatcherState({
  listening,
  lastSignalAt,
  compact = false,
  className,
}: {
  listening: boolean
  lastSignalAt: string | null | undefined
  compact?: boolean
  className?: string
}) {
  const state = listening ? 'listening' : 'not-listening'
  if (compact) {
    return (
      <span data-watcher-state={state} className={cn(listening ? 'text-muted' : 'text-attention', className)}>
        {listening ? (
          lastSignalAt ? (
            <>
              Watcher listening · last signal <SignalTime value={lastSignalAt} />.
            </>
          ) : (
            'Watcher listening.'
          )
        ) : (
          <>
            No watcher is listening.{' '}
            {lastSignalAt ? (
              <>
                Last signal <SignalTime value={lastSignalAt} />.
              </>
            ) : (
              'No signal has arrived.'
            )}
          </>
        )}
      </span>
    )
  }
  const Icon = listening ? RadioTower : Radio
  return (
    <span
      data-watcher-state={state}
      className={cn('inline-flex min-w-0 flex-wrap items-baseline gap-x-1.5', className)}
    >
      <Icon aria-hidden className={cn('size-3 shrink-0 self-center', listening ? 'text-positive' : 'text-faint')} />
      <span className={listening ? 'text-foreground' : 'text-attention'}>
        {listening ? 'A watcher is listening.' : 'No watcher is listening.'}
      </span>
      {/* A real space, so the two sentences read apart in text and to a
          screen reader. The flex gap only spaces them on screen. */}{' '}
      <span className="text-muted">
        {lastSignalAt ? (
          <>
            Last signal <SignalTime value={lastSignalAt} />.
          </>
        ) : (
          'No signal has arrived.'
        )}
      </span>
    </span>
  )
}
