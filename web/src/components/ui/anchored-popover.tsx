import { type ReactNode, type RefObject, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { cn } from '../../lib/utils'

// The space kept between the panel and the edges of the viewport, and between
// the panel and its trigger, in CSS pixels.
const MARGIN = 8
const GAP = 6

const FOCUSABLE = 'a[href], button, input, select, textarea, summary, [tabindex]'

// Returns focus to the trigger once a press outside the panel has settled,
// unless that press gave focus to another element. A mouse or touch press
// moves focus before its click, so the check runs at the click, or after one
// second for a press that ends in no click. A trigger that a refresh removed
// takes no focus.
function restoreAfterPress(trigger: HTMLElement | null) {
  let done = false
  const restore = () => {
    if (done) return
    done = true
    document.removeEventListener('click', restore, true)
    const active = document.activeElement
    if (trigger?.isConnected && (active === null || active === document.body)) trigger.focus({ preventScroll: true })
  }
  document.addEventListener('click', restore, { capture: true, once: true })
  window.setTimeout(restore, 1000)
}

/**
 * A controlled, read-only panel anchored under a trigger button. The caller
 * owns the open state and the trigger, which carries `aria-expanded` and
 * `aria-controls={id}`. The panel renders in a body portal with fixed
 * positioning, so an ancestor that scrolls or clips does not cut it. It keeps
 * inside the viewport and scrolls inside itself when it is taller than the
 * space under the trigger. It sits under the z-40 sheets and dialogs.
 *
 * The panel takes focus when it opens. Escape and a pointer down outside the
 * panel and its trigger close it and return focus to the trigger, unless the
 * press gave focus to another control. Tab and Shift+Tab close it and continue
 * from the trigger. A press on the trigger is the caller's toggle. The
 * document listeners exist only while it is open, as in `DropdownMenu`. It
 * holds facts to read, so it takes no menu role or menu keys.
 */
export function AnchoredPopover({
  id,
  label,
  trigger,
  onClose,
  className,
  children,
}: {
  id: string
  label: string
  trigger: RefObject<HTMLElement | null>
  onClose: () => void
  className?: string
  children: ReactNode
}) {
  const panel = useRef<HTMLDivElement>(null)
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose
  const [position, setPosition] = useState<{ top: number; left: number; maxHeight: number } | null>(null)
  const placeRef = useRef<() => void>(() => {})

  // Measure the trigger and the panel, prefer the space under the trigger, and
  // keep the panel inside the viewport margins.
  useLayoutEffect(() => {
    const place = () => {
      const anchor = trigger.current
      const element = panel.current
      if (!anchor?.isConnected || !element) return
      const rect = anchor.getBoundingClientRect()
      const viewportWidth = document.documentElement.clientWidth
      const viewportHeight = window.innerHeight
      const width = element.offsetWidth
      const top = Math.min(rect.bottom + GAP, viewportHeight - MARGIN)
      const left = Math.max(MARGIN, Math.min(rect.left, viewportWidth - width - MARGIN))
      const maxHeight = Math.max(0, viewportHeight - top - MARGIN)
      setPosition((current) =>
        current && current.top === top && current.left === left && current.maxHeight === maxHeight
          ? current
          : { top, left, maxHeight },
      )
    }
    placeRef.current = place
    place()
    window.addEventListener('resize', place)
    // Capture catches the scroll of any ancestor, such as the strip that
    // holds the trigger.
    window.addEventListener('scroll', place, true)
    const observer = new ResizeObserver(place)
    if (trigger.current) observer.observe(trigger.current)
    if (panel.current) observer.observe(panel.current)
    return () => {
      window.removeEventListener('resize', place)
      window.removeEventListener('scroll', place, true)
      observer.disconnect()
    }
  }, [trigger])

  // Measure again after every render while the panel is open. A refresh can
  // reorder the caller's triggers and move this one without changing its
  // size, which neither ResizeObserver nor a scroll or resize event reports.
  // The caller renders the panel in the same commit, so this runs after the
  // move. An unchanged position keeps the state and renders nothing.
  useLayoutEffect(() => {
    placeRef.current()
  })

  useEffect(() => {
    panel.current?.focus({ preventScroll: true })
    const inside = (target: EventTarget | null) =>
      target instanceof Node && (panel.current?.contains(target) || trigger.current?.contains(target))
    const onPointerDown = (event: PointerEvent) => {
      if (inside(event.target)) return
      const anchor = trigger.current
      onCloseRef.current()
      // A press on another control, such as the next entry, keeps the focus
      // that control takes.
      const target = event.target instanceof Element ? event.target : null
      if (!target?.closest(FOCUSABLE)) restoreAfterPress(anchor)
    }
    const onKeyDown = (event: KeyboardEvent) => {
      const anchor = trigger.current
      if (event.key === 'Escape') {
        event.stopImmediatePropagation()
        onCloseRef.current()
        if (anchor?.isConnected) anchor.focus({ preventScroll: true })
        return
      }
      // Tab moves on from the trigger: focusing the trigger here, before the
      // browser's own Tab step, keeps the page's focus order.
      if (event.key === 'Tab' && panel.current?.contains(document.activeElement)) {
        onCloseRef.current()
        if (anchor?.isConnected) anchor.focus({ preventScroll: true })
      }
    }
    document.addEventListener('pointerdown', onPointerDown, true)
    document.addEventListener('keydown', onKeyDown, true)
    return () => {
      document.removeEventListener('pointerdown', onPointerDown, true)
      document.removeEventListener('keydown', onKeyDown, true)
    }
  }, [trigger])

  return createPortal(
    <div
      ref={panel}
      id={id}
      role="dialog"
      aria-label={label}
      tabIndex={-1}
      data-anchored-popover
      style={
        position
          ? { top: position.top, left: position.left, maxHeight: position.maxHeight }
          : // Unplaced for one layout pass: transparent rather than hidden,
            // so the panel can take focus.
            { top: 0, left: 0, opacity: 0, pointerEvents: 'none' }
      }
      className={cn(
        'fixed z-30 w-72 max-w-[calc(100vw-16px)] overflow-y-auto rounded-md border border-border bg-background p-3 text-sm shadow-lg outline-none',
        className,
      )}
    >
      {children}
    </div>,
    document.body,
  )
}
