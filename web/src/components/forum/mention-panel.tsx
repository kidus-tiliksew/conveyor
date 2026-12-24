import { Bot, User } from 'lucide-react'
import {
  type CSSProperties,
  type KeyboardEvent,
  type TextareaHTMLAttributes,
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
} from 'react'
import { createPortal } from 'react-dom'
import { insertMention, type MentionOption, mentionAtCaret, mentionOptions } from '../../lib/forum'
import type { ForumAgent, ForumMember } from '../../lib/types'
import { cn } from '../../lib/utils'
import { usePickerMovement } from '../ui/use-picker-movement'

// The `@` mention picker (req-forum AC-6.3; component-forum invariant 10). It
// lists active members and registered agent handles that match the typed
// token, inserts `@<user ID>` for a person and `@<handle>` for an agent, and
// replaces only the token at the caret. The textarea keeps focus: arrows move
// the choice, Enter or Tab picks it, and Escape closes the list.

// The field style of ui/input's Textarea, on a textarea this component owns
// so it can read the caret.
const textareaClasses =
  'w-full rounded-md border border-edge bg-card px-2.5 py-1.5 text-sm text-foreground shadow-xs placeholder:text-faint outline-none transition-colors hover:border-edge focus:border-primary focus-visible:outline-2 focus-visible:outline-offset-0 focus-visible:outline-primary/25 disabled:opacity-50 min-h-20 resize-y leading-[1.55]'

// Style properties the caret mirror copies so its text wraps like the
// textarea's.
const mirroredProperties = [
  'boxSizing',
  'width',
  'borderTopWidth',
  'borderRightWidth',
  'borderBottomWidth',
  'borderLeftWidth',
  'borderStyle',
  'paddingTop',
  'paddingRight',
  'paddingBottom',
  'paddingLeft',
  'fontStyle',
  'fontVariant',
  'fontWeight',
  'fontStretch',
  'fontSize',
  'fontSizeAdjust',
  'lineHeight',
  'fontFamily',
  'textAlign',
  'textTransform',
  'textIndent',
  'letterSpacing',
  'wordSpacing',
  'tabSize',
  'overflowWrap',
  'wordBreak',
] as const

type CaretBox = { left: number; top: number; height: number }

// The caret's box in viewport coordinates, measured with a hidden mirror of
// the textarea that holds the text up to the caret.
function caretBox(textarea: HTMLTextAreaElement, position: number): CaretBox {
  const style = window.getComputedStyle(textarea)
  const mirror = document.createElement('div')
  const target = mirror.style as unknown as Record<string, string>
  const source = style as unknown as Record<string, string>
  for (const property of mirroredProperties) target[property] = source[property]
  mirror.style.position = 'absolute'
  mirror.style.visibility = 'hidden'
  mirror.style.top = '0'
  mirror.style.left = '-10000px'
  mirror.style.whiteSpace = 'pre-wrap'
  mirror.style.overflow = 'hidden'
  mirror.style.height = 'auto'
  mirror.style.width = `${textarea.offsetWidth}px`
  mirror.textContent = textarea.value.slice(0, position)
  const marker = document.createElement('span')
  marker.textContent = textarea.value.slice(position, position + 1) || '​'
  mirror.appendChild(marker)
  document.body.appendChild(mirror)
  const lineHeight = Number.parseFloat(style.lineHeight) || marker.offsetHeight || 20
  const offsetTop = marker.offsetTop
  const offsetLeft = marker.offsetLeft
  mirror.remove()
  const rect = textarea.getBoundingClientRect()
  // A caret scrolled out of the textarea is pinned to its visible edge.
  const top = Math.min(Math.max(rect.top + offsetTop - textarea.scrollTop, rect.top), rect.bottom - lineHeight)
  const left = Math.min(Math.max(rect.left + offsetLeft - textarea.scrollLeft, rect.left), rect.right)
  return { left, top, height: lineHeight }
}

type PanelPlacement = { left: number; top: number; width: number; height: number }

// Places the panel's border box inside the visual viewport (component-web-
// dashboard containment rule; plan "Containment invariant"). Below the caret
// first, above when that side has more room, then capped to the room left.
// When neither side holds one row, the panel takes the whole safe viewport
// and may cover the caret. Undefined means even the panel's chrome does not
// fit, so the panel hides.
function placePanel(
  caret: CaretBox,
  natural: { width: number; height: number },
  chrome: number,
  rowHeight: number,
): PanelPlacement | undefined {
  const viewport = window.visualViewport
  const viewLeft = viewport?.offsetLeft ?? 0
  const viewTop = viewport?.offsetTop ?? 0
  const viewWidth = viewport?.width ?? window.innerWidth
  const viewHeight = viewport?.height ?? window.innerHeight
  const gutter = Math.max(0, Math.min(8, Math.floor(Math.min(viewWidth, viewHeight) / 40)))
  const near = viewTop + gutter
  const far = viewTop + viewHeight - gutter
  const left0 = viewLeft + gutter
  const right0 = viewLeft + viewWidth - gutter
  const safeHeight = Math.max(0, far - near)
  const safeWidth = Math.max(0, right0 - left0)
  if (safeHeight <= chrome || safeWidth <= chrome) return undefined
  const width = Math.min(natural.width, safeWidth)
  const caretBottom = caret.top + caret.height
  const below = Math.max(0, far - caretBottom)
  const above = Math.max(0, caret.top - near)
  const need = Math.max(natural.height, chrome)
  const minimum = Math.min(need, chrome + rowHeight)
  let top: number
  let height: number
  if (need <= below) {
    top = caretBottom
    height = need
  } else if (above > below) {
    height = Math.min(need, above)
    top = caret.top - height
  } else {
    height = Math.min(need, below)
    top = caretBottom
  }
  if (height < minimum) {
    height = Math.min(need, safeHeight)
    top = near
  }
  // A caret outside the viewport can leave more room on one side than the
  // viewport holds; the panel never grows past the safe height.
  height = Math.min(height, safeHeight)
  const clampedTop = Math.min(Math.max(top, near), far - height)
  const clampedLeft = Math.min(Math.max(caret.left, left0), right0 - width)
  return { left: clampedLeft, top: clampedTop, width, height }
}

const panelChrome = 2 + 8 // 1px borders and 4px padding on each side
const naturalWidth = 320
const naturalMaxHeight = 288

export function MentionTextarea({
  value,
  onChange,
  members,
  agents,
  className,
  ...props
}: Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, 'value' | 'onChange'> & {
  value: string
  onChange: (next: string) => void
  members: ForumMember[]
  agents: ForumAgent[]
}) {
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  const listId = useId()
  const [caret, setCaret] = useState(0)
  const [focused, setFocused] = useState(false)
  const [dismissedAt, setDismissedAt] = useState<number | undefined>(undefined)
  const [active, setActive] = useState(0)
  const [placement, setPlacement] = useState<PanelPlacement | undefined>(undefined)
  const pendingCaret = useRef<number | undefined>(undefined)
  const isMovement = usePickerMovement()

  const token = focused && !props.readOnly && !props.disabled ? mentionAtCaret(value, caret) : undefined
  const options = token && token.start !== dismissedAt ? mentionOptions(token.query, members, agents) : []
  const open = options.length > 0
  const activeIndex = Math.min(active, Math.max(options.length - 1, 0))

  const syncCaret = () => {
    setCaret(textareaRef.current?.selectionStart ?? 0)
    if (textareaRef.current && document.activeElement === textareaRef.current) setFocused(true)
  }

  // The caret moves without an input event too: arrows, clicks, and
  // selection changes from outside the keyboard.
  useEffect(() => {
    const onSelectionChange = () => {
      const textarea = textareaRef.current
      if (textarea && document.activeElement === textarea) setCaret(textarea.selectionStart ?? 0)
    }
    document.addEventListener('selectionchange', onSelectionChange)
    return () => document.removeEventListener('selectionchange', onSelectionChange)
  }, [])

  useLayoutEffect(() => {
    if (pendingCaret.current === undefined || !textareaRef.current) return
    textareaRef.current.setSelectionRange(pendingCaret.current, pendingCaret.current)
    setCaret(pendingCaret.current)
    pendingCaret.current = undefined
  })

  const place = useCallback(() => {
    const textarea = textareaRef.current
    const list = listRef.current
    if (!textarea || !list || !token) return setPlacement(undefined)
    const box = caretBox(textarea, caret)
    const firstRow = list.firstElementChild as HTMLElement | null
    const rowHeight = firstRow?.offsetHeight || 28
    const natural = { width: naturalWidth, height: Math.min(list.scrollHeight + panelChrome, naturalMaxHeight) }
    const next = placePanel(box, natural, panelChrome, rowHeight)
    setPlacement((current) =>
      current &&
      next &&
      current.left === next.left &&
      current.top === next.top &&
      current.width === next.width &&
      current.height === next.height
        ? current
        : next,
    )
  }, [caret, token])

  // Recomputed before paint on every edit and on scroll, resize, visual
  // viewport movement, and a change in the list's size.
  useLayoutEffect(() => {
    if (!open) {
      setPlacement(undefined)
      return
    }
    place()
  }, [open, place, options.length, value])
  useEffect(() => {
    if (!open) return
    const viewport = window.visualViewport
    window.addEventListener('scroll', place, true)
    window.addEventListener('resize', place)
    viewport?.addEventListener('resize', place)
    viewport?.addEventListener('scroll', place)
    const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(() => place()) : undefined
    if (listRef.current) observer?.observe(listRef.current)
    return () => {
      window.removeEventListener('scroll', place, true)
      window.removeEventListener('resize', place)
      viewport?.removeEventListener('resize', place)
      viewport?.removeEventListener('scroll', place)
      observer?.disconnect()
    }
  }, [open, place])

  useEffect(() => {
    if (!open) return
    const option = document.getElementById(`${listId}-option-${activeIndex}`)
    option?.scrollIntoView({ block: 'nearest' })
  }, [activeIndex, listId, open])

  const choose = (option: MentionOption) => {
    if (!token) return
    const next = insertMention(value, token, option.token)
    pendingCaret.current = next.caret
    setActive(0)
    onChange(next.text)
    textareaRef.current?.focus()
  }

  const onKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
    // A hidden list (no room for even its frame) takes no keys: Enter and Tab
    // keep their normal meaning (plan "Containment invariant").
    if (open && placement) {
      if (event.key === 'ArrowDown') {
        event.preventDefault()
        setActive((current) => (Math.min(current, options.length - 1) + 1) % options.length)
        return
      }
      if (event.key === 'ArrowUp') {
        event.preventDefault()
        setActive((current) => (Math.min(current, options.length - 1) - 1 + options.length) % options.length)
        return
      }
      if (event.key === 'Enter' || event.key === 'Tab') {
        event.preventDefault()
        choose(options[activeIndex])
        return
      }
      if (event.key === 'Escape') {
        event.preventDefault()
        event.stopPropagation()
        setDismissedAt(token?.start)
        return
      }
    }
    props.onKeyDown?.(event)
  }

  const style: CSSProperties | undefined = placement
    ? {
        position: 'fixed',
        left: placement.left,
        top: placement.top,
        width: placement.width,
        height: placement.height,
      }
    : { position: 'fixed', left: -10000, top: 0, width: naturalWidth, visibility: 'hidden' }

  return (
    <>
      <textarea
        {...props}
        ref={textareaRef}
        value={value}
        className={cn(textareaClasses, className)}
        role="combobox"
        aria-autocomplete="list"
        aria-expanded={open && placement !== undefined}
        aria-controls={open ? listId : undefined}
        aria-activedescendant={open && placement ? `${listId}-option-${activeIndex}` : undefined}
        onChange={(event) => {
          onChange(event.target.value)
          setCaret(event.target.selectionStart ?? 0)
          setFocused(true)
          setDismissedAt(undefined)
          setActive(0)
        }}
        onSelect={syncCaret}
        onKeyUp={syncCaret}
        onClick={syncCaret}
        onFocus={(event) => {
          setFocused(true)
          syncCaret()
          props.onFocus?.(event)
        }}
        onBlur={(event) => {
          // A window blur keeps the textarea as the active element; only a
          // real move of focus closes the list.
          if (document.activeElement !== event.currentTarget) setFocused(false)
          props.onBlur?.(event)
        }}
        onKeyDown={onKeyDown}
      />
      {open &&
        createPortal(
          <div
            ref={panelRef}
            data-mention-panel
            style={style}
            className="z-50 box-border overflow-y-auto rounded-md border border-border bg-card p-1 shadow-lg"
          >
            <div ref={listRef} id={listId} role="listbox" aria-label="Mention someone" className="min-w-0">
              {options.map((option, index) => (
                <div
                  key={`${option.kind}:${option.token}`}
                  tabIndex={-1}
                  id={`${listId}-option-${index}`}
                  role="option"
                  aria-selected={index === activeIndex}
                  aria-label={
                    option.kind === 'person'
                      ? `Person ${option.label}, ${option.detail}`
                      : `Agent ${option.label}${option.detail ? `, ${option.detail}` : ''}`
                  }
                  onMouseDown={(event) => event.preventDefault()}
                  onClick={() => choose(option)}
                  onKeyDown={(event) => {
                    if (event.key === 'Enter') choose(option)
                  }}
                  onPointerMove={(event) => {
                    if (isMovement(event)) setActive(index)
                  }}
                  className={cn(
                    'flex min-w-0 cursor-pointer items-start gap-2 rounded px-2 py-1 text-sm',
                    index === activeIndex ? 'bg-raised' : '',
                  )}
                >
                  {option.kind === 'person' ? (
                    <User aria-hidden="true" className="mt-0.5 size-3.5 shrink-0 text-faint" />
                  ) : (
                    <Bot aria-hidden="true" className="mt-0.5 size-3.5 shrink-0 text-primary" />
                  )}
                  <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
                    <span className="font-medium">{option.label}</span>{' '}
                    <span className="text-xs text-faint">
                      {option.kind === 'person' ? 'Member' : 'Agent'}
                      {option.detail ? ` · ${option.detail}` : ''}
                    </span>
                  </span>
                </div>
              ))}
            </div>
          </div>,
          document.body,
        )}
    </>
  )
}
