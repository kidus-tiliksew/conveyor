import { type PointerEvent as ReactPointerEvent, useCallback, useEffect, useRef } from 'react'

// Tells a picker row whether a pointer event is a real movement. A browser can
// report hover, and even a pointermove, for a pointer that rests while a list
// opens or scrolls under it. So an event at the place that the pointer already
// had is no movement and must not change a keyboard choice.
//
// Call it in the component that owns the list, not in the list: the hook has
// to know where the pointer rests before the list opens under it.
export function usePickerMovement() {
  const points = useRef(new Map<number, { x: number; y: number }>())
  const movements = useRef(new WeakSet<Event>())

  useEffect(() => {
    // The capture phase on the document runs before every React handler, so a
    // row's handler finds its event already judged.
    const onPointerMove = (event: PointerEvent) => {
      // A finger scrolls the list and picks with a tap, so it never hovers.
      if (event.pointerType === 'touch') return
      const last = points.current.get(event.pointerId)
      // The first event of a pointer has no earlier place, and Chromium reports
      // zero movementX and movementY for it even when the pointer moved. It
      // counts as a movement, or Enter would act on the row left behind.
      const moved = !last || last.x !== event.clientX || last.y !== event.clientY
      points.current.set(event.pointerId, { x: event.clientX, y: event.clientY })
      if (moved) movements.current.add(event)
    }
    document.addEventListener('pointermove', onPointerMove, true)
    return () => document.removeEventListener('pointermove', onPointerMove, true)
  }, [])

  return useCallback((event: ReactPointerEvent) => movements.current.has(event.nativeEvent), [])
}
