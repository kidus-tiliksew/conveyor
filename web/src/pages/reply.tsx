import { type FormEvent, type ReactNode, useEffect, useRef, useState } from 'react'
import { Button } from '../components/ui/button'
import { Textarea } from '../components/ui/input'
import { fetchReplyForm, type ReplyFormResult, type ReplySendResult, sendReplyMessage } from '../lib/api'
import type { ReplyMessageType } from '../lib/types'

// The longest message the server takes, in characters after the white space
// at its ends is removed (component-reply-links invariant 8).
const replyTextLimit = 2_000

// The link's value as the address holds it: everything after `#`. The page
// leaves the fragment in the address and sends the value only in the body of
// the two public routes (component-reply-links invariant 6).
function readFragment() {
  const hash = window.location.hash
  return hash.startsWith('#') ? hash.slice(1) : hash
}

function useFragment() {
  const [link, setLink] = useState(readFragment)
  useEffect(() => {
    const onChange = () => setLink(readFragment())
    window.addEventListener('hashchange', onChange)
    return () => window.removeEventListener('hashchange', onChange)
  }, [])
  return link
}

// The page judges a draft by the rules of the message route
// (internal/httpapi/reply_link_public.go, decodeReplyMessage;
// component-reply-links invariant 8), point by point:
//
// | Rule | Server (Go) | Page |
// | --- | --- | --- |
// | Valid text | `utf8.Valid` and no escaped lone surrogate | no lone UTF-16 surrogate, which JSON.stringify would escape |
// | NUL | `strings.ContainsRune(text, 0)` on the whole text, before trimming | `text.includes('\0')` on the whole text |
// | Trim | `strings.TrimSpace`, which removes `unicode.IsSpace` at both ends | `serverSpaceAtEnds`, the same set |
// | Count | `utf8.RuneCountInString` of the trimmed text | code points of the trimmed text |
// | Limit | 1 to 2,000 | 1 to 2,000 |
//
// JavaScript's `trim` differs from `strings.TrimSpace`: it removes U+FEFF,
// which Go keeps, and keeps U+0085, which Go removes. The page therefore
// never uses `trim`. It sends the text with the same white space removed, so
// the stored message is the same and a valid draft with long white space at
// its ends cannot pass the 16 KiB body limit. The draft on screen stays as
// the person typed it.
//
// `unicode.IsSpace` is true for U+0009 to U+000D, U+0020, U+0085, U+00A0,
// U+1680, U+2000 to U+200A, U+2028, U+2029, U+202F, U+205F, and U+3000.
const serverSpaceAtEnds =
  /^[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+|[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+$/g
const loneSurrogate = /[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/

function serverTrim(text: string) {
  return text.replace(serverSpaceAtEnds, '')
}

// Characters as the server counts them: Unicode code points, after the white
// space at the ends is removed.
function characterCount(text: string) {
  return [...serverTrim(text)].length
}

// The checks run in the server's order: the choice, valid text, NUL, and then
// the count of the trimmed text.
function draftProblem(type: ReplyMessageType | undefined, text: string) {
  if (!type) return 'Choose a problem or a request.'
  if (loneSurrogate.test(text) || text.includes('\0'))
    return 'The message holds a character that Conveyor cannot take. Remove it.'
  const count = characterCount(text)
  if (count === 0) return 'Write a message.'
  if (count > replyTextLimit) return 'The message is longer than 2,000 characters. Make it shorter.'
  return undefined
}

const refusedFieldNames: Record<string, string> = {
  type: 'The choice',
  text: 'The message',
  body: 'The request',
}

// The reason of a 400 `invalid_message`: the server's field and its short
// phrase, which repeats no submitted value.
function refusalText(field: string, message: string) {
  const name = refusedFieldNames[field] ?? 'A field'
  return message ? `${name} ${message.replace(/[.!?]$/, '')}.` : `Conveyor did not take ${name.toLowerCase()}.`
}

/**
 * The reply page at `/reply#<value>` (component-reply-links invariant 14;
 * req-production-feedback AC-9.2 to AC-9.4; req-security-boundaries AC-1.6).
 * It mounts outside the shell, so it reads no workspace list and no account,
 * opens no stream, and redirects nowhere. It is the same for a person who is
 * signed in: the two public requests send no cookie.
 */
export function ReplyPage() {
  const link = useFragment()
  return (
    <main className="min-h-dvh bg-background px-4 py-10 text-foreground sm:px-6 sm:py-16">
      {/* Keyed by the value, so nothing of one link's form, draft, or
          request outlives a change of the fragment. */}
      <ReplyForm key={link} link={link} />
    </main>
  )
}

type ReadState = { kind: 'loading' } | ReplyFormResult
type SendState = { kind: 'idle' } | { kind: 'sending' } | { kind: 'invalid'; message: string } | ReplySendResult

function ReplyForm({ link }: { link: string }) {
  const [read, setRead] = useState<ReadState>({ kind: 'loading' })
  const [readAttempt, setReadAttempt] = useState(0)
  // The one form read of each attempt. StrictMode runs the effect twice, and
  // the second run attaches to the same read instead of sending another.
  const flight = useRef<{ attempt: number; promise: Promise<ReplyFormResult> } | null>(null)
  const [type, setType] = useState<ReplyMessageType | undefined>()
  const [text, setText] = useState('')
  const [send, setSend] = useState<SendState>({ kind: 'idle' })
  // Set while a message is in flight, so a second click sends nothing.
  const sending = useRef(false)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  useEffect(() => {
    if (!link) {
      setRead({ kind: 'not_found' })
      return
    }
    if (flight.current?.attempt !== readAttempt)
      flight.current = { attempt: readAttempt, promise: fetchReplyForm(link) }
    let active = true
    void flight.current.promise.then((result) => {
      if (active) setRead(result)
    })
    return () => {
      active = false
    }
  }, [link, readAttempt])

  const retryRead = () => {
    if (read.kind === 'loading') return
    setRead({ kind: 'loading' })
    setReadAttempt((attempt) => attempt + 1)
  }

  const submit = async (event?: FormEvent) => {
    event?.preventDefault()
    if (sending.current) return
    const problem = draftProblem(type, text)
    if (problem || !type) {
      setSend({ kind: 'invalid', message: problem ?? 'Choose a problem or a request.' })
      return
    }
    sending.current = true
    setSend({ kind: 'sending' })
    const result = await sendReplyMessage(link, type, serverTrim(text))
    sending.current = false
    if (mounted.current) setSend(result)
  }

  // An edit ends a refusal of the draft. A notice about a send that Conveyor
  // did not confirm, or about too many messages, stays until the next send.
  const clearRefusal = () =>
    setSend((state) => (state.kind === 'invalid' || state.kind === 'refused' ? { kind: 'idle' } : state))

  const writeAnother = () => {
    setType(undefined)
    setText('')
    setSend({ kind: 'idle' })
    window.requestAnimationFrame(() => document.getElementById('reply-text')?.focus())
  }

  // A link that is not active, on the first read or on sending: the heading
  // of the dashboard's not-found page with a sentence of the reply page's own.
  if (read.kind === 'not_found' || send.kind === 'not_found') return <LinkNotActive draft={text} />

  if (read.kind === 'loading')
    return (
      <Card state="loading">
        <p role="status" className="text-center text-sm text-muted">
          Opening the form…
        </p>
      </Card>
    )

  if (read.kind !== 'form')
    return (
      <Card state={read.kind === 'too_many' ? 'read-too-many' : 'read-failed'}>
        <h1 className="text-lg font-semibold tracking-tight">Could not open the form</h1>
        <p role="alert" className="mt-2 text-sm leading-6 text-muted">
          {read.kind === 'too_many'
            ? 'Too many requests came from your network. Try again later.'
            : 'Conveyor did not answer. Check your connection and try again.'}
        </p>
        <Button className="mt-4" onClick={retryRead}>
          Try again
        </Button>
      </Card>
    )

  const sent = send.kind === 'sent'
  const busy = send.kind === 'sending'
  const locked = sent || busy
  const count = characterCount(text)
  const over = count > replyTextLimit
  const formState = send.kind === 'idle' ? 'form' : send.kind

  return (
    <Card state={formState}>
      {/* The crate's name prints as plain text (invariant 13). */}
      <h1 className="break-words text-lg font-semibold tracking-tight" data-reply-crate>
        {read.crateName}
      </h1>
      <p className="mt-1 text-sm leading-6 text-muted">
        Tell the team about a problem, or ask for something. Do not write a password or other secret.
      </p>
      <form className="mt-5 space-y-4" onSubmit={(event) => void submit(event)} noValidate>
        <fieldset disabled={locked}>
          <legend className="text-sm font-medium">What do you want to send?</legend>
          <div className="mt-2 flex flex-wrap gap-x-5 gap-y-2">
            {(
              [
                ['problem', 'A problem'],
                ['request', 'A request'],
              ] as const
            ).map(([value, label]) => (
              <label key={value} className="flex items-center gap-2 text-sm">
                <input
                  type="radio"
                  name="reply-type"
                  value={value}
                  checked={type === value}
                  onChange={() => {
                    setType(value)
                    clearRefusal()
                  }}
                  className="size-4 accent-primary"
                />
                {label}
              </label>
            ))}
          </div>
        </fieldset>
        <div>
          <label htmlFor="reply-text" className="text-sm font-medium">
            Message
          </label>
          <Textarea
            id="reply-text"
            className="mt-1.5"
            rows={7}
            value={text}
            readOnly={locked}
            aria-describedby="reply-count"
            aria-invalid={over || undefined}
            onChange={(event) => {
              setText(event.target.value)
              clearRefusal()
            }}
          />
          <p
            id="reply-count"
            className={over ? 'mt-1 text-xs text-failure' : 'mt-1 text-xs text-muted'}
            data-reply-count
          >
            {count.toLocaleString('en')} of {replyTextLimit.toLocaleString('en')} characters
          </p>
        </div>
        <SendNotice send={send} />
        <div className="flex flex-wrap gap-2">
          {sent ? (
            <Button type="button" onClick={writeAnother}>
              Write another
            </Button>
          ) : (
            <Button type="submit" disabled={busy}>
              {busy ? 'Sending…' : send.kind === 'unavailable' ? 'Send again' : 'Send'}
            </Button>
          )}
        </div>
      </form>
    </Card>
  )
}

function SendNotice({ send }: { send: SendState }) {
  switch (send.kind) {
    case 'sent':
      return (
        <p role="status" className="rounded-md bg-positive-soft px-3 py-2 text-sm text-positive" data-reply-notice>
          Conveyor received your message. Your text stays below until you write another.
        </p>
      )
    case 'invalid':
      return (
        <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure" data-reply-notice>
          {send.message}
        </p>
      )
    case 'refused':
      return (
        <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure" data-reply-notice>
          {refusalText(send.field, send.message)}
        </p>
      )
    case 'too_many':
      return (
        <p role="alert" className="rounded-md bg-attention-soft px-3 py-2 text-sm text-attention" data-reply-notice>
          Too many messages were sent. Your text is still here. Try again later.
        </p>
      )
    case 'unavailable':
      return (
        <p role="alert" className="rounded-md bg-failure-soft px-3 py-2 text-sm text-failure" data-reply-notice>
          Conveyor did not confirm your message. It may not have arrived. Your text is still here, so you can send it
          again.
        </p>
      )
    default:
      return null
  }
}

function Card({ state, children }: { state: string; children: ReactNode }) {
  return (
    <section
      className="mx-auto w-full max-w-lg rounded-xl border border-border bg-card p-5 shadow-sm sm:p-7"
      data-reply-state={state}
    >
      {children}
    </section>
  )
}

function LinkNotActive({ draft }: { draft: string }) {
  return (
    <Card state="not-found">
      <h1 className="text-lg font-semibold tracking-tight">Page not found</h1>
      <p className="mt-2 text-sm leading-6 text-muted">
        This reply link may have stopped working. Ask the person who gave it to you for a new link.
      </p>
      {draft && (
        <div className="mt-5">
          <label htmlFor="reply-draft" className="text-sm font-medium">
            Your text, so you can copy it
          </label>
          <Textarea id="reply-draft" className="mt-1.5" rows={7} value={draft} readOnly />
        </div>
      )}
    </Card>
  )
}
