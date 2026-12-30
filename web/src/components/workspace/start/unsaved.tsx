import { createContext, type ReactNode, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import type { Entry } from './use-interview-draft'

export type UnsavedEntry = Entry & { key: string }

// Every form reports its unsaved text here, so leaving, reviewing, and reading
// a newer draft can all protect it.
type Unsaved = {
  entries: UnsavedEntry[]
  report: (key: string, entry: Entry | undefined) => void
}

/** Why the forms are off: this page saves now, or the draft cannot take a change yet. */
export type Busy = 'saving' | 'locked' | false

export const outlineKey = 'outline'
const questionPrefix = 'question:'
export const questionKey = (id: string) => `${questionPrefix}${id}`
/** The question that a key names, or undefined for the text of another form. */
export const keyedQuestion = (key: string) =>
  key.startsWith(questionPrefix) ? key.slice(questionPrefix.length) : undefined

const UnsavedContext = createContext<Unsaved>({ entries: [], report: () => {} })

export function UnsavedProvider({ children }: { children: ReactNode }) {
  const held = useRef(new Map<string, Entry>())
  const [entries, setEntries] = useState<UnsavedEntry[]>([])
  const report = useCallback((key: string, entry: Entry | undefined) => {
    if (entry) held.current.set(key, entry)
    else if (!held.current.delete(key)) return
    setEntries([...held.current].map(([name, item]) => ({ key: name, ...item })))
  }, [])
  const value = useMemo(() => ({ entries, report }), [entries, report])
  return <UnsavedContext.Provider value={value}>{children}</UnsavedContext.Provider>
}

export function useUnsaved() {
  return useContext(UnsavedContext)
}

/**
 * Reports text while it is not empty. A form that closes takes its text back,
 * unless the page keeps that text and `keep` is set.
 */
export function useReportUnsaved(key: string, label: string, text: string, keep = false) {
  const { report } = useContext(UnsavedContext)
  useEffect(() => {
    report(key, text ? { label, text } : undefined)
  }, [key, label, report, text])
  useEffect(() => (keep ? undefined : () => report(key, undefined)), [keep, key, report])
}
