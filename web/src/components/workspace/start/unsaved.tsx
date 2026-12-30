import { createContext, type ReactNode, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import type { Entry } from './use-interview-draft'

// Every open form reports its unsaved text here, so leaving, reviewing, and
// reading a newer draft can all protect it.
type Unsaved = {
  entries: Entry[]
  /** The open form of the outline holds text. */
  outline: boolean
  report: (key: string, entry: Entry | undefined) => void
}

/** Why the forms are off: this page saves now, or the draft cannot take a change yet. */
export type Busy = 'saving' | 'locked' | false

const UnsavedContext = createContext<Unsaved>({ entries: [], outline: false, report: () => {} })

export function UnsavedProvider({ children }: { children: ReactNode }) {
  const held = useRef(new Map<string, Entry>())
  const [entries, setEntries] = useState<Entry[]>([])
  const report = useCallback((key: string, entry: Entry | undefined) => {
    if (entry) held.current.set(key, entry)
    else if (!held.current.delete(key)) return
    setEntries([...held.current.values()])
  }, [])
  const value = useMemo(() => ({ entries, outline: held.current.has('outline'), report }), [entries, report])
  return <UnsavedContext.Provider value={value}>{children}</UnsavedContext.Provider>
}

export function useUnsaved() {
  return useContext(UnsavedContext)
}

/** Reports text while it is not empty, and takes it back when the form closes. */
export function useReportUnsaved(key: string, label: string, text: string) {
  const { report } = useContext(UnsavedContext)
  useEffect(() => {
    report(key, text ? { label, text } : undefined)
  }, [key, label, report, text])
  useEffect(() => () => report(key, undefined), [key, report])
}
