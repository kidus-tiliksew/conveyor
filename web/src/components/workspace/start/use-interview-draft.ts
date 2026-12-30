import { useNavigate } from '@tanstack/react-router'
import { useCallback, useEffect, useRef, useState } from 'react'
import { createInterview, fetchInterview, InterviewRequestError, saveInterview } from '../../../lib/api'
import { errorMessage } from '../../../lib/errors'
import { draftSizeProblem } from '../../../lib/interview'
import type { InterviewRecord, InterviewState } from '../../../lib/types'

/** What a person entered, in words that they can read back after a refused save. */
export type Entry = { label: string; text: string }

export type SaveProblem = {
  /** conflict: another client saved first. built: the interview can never change again. */
  kind: 'failed' | 'conflict' | 'built'
  message: string
  entry: Entry
}

export type InterviewDraft = ReturnType<typeof useInterviewDraft>

/**
 * The one copy of a saved interview on the page. It stays out of the query
 * cache: a read that a timer or window focus repeats could replace the revision
 * that the person is looking at, and a save must name exactly that one.
 */
export function useInterviewDraft(workspace: string, interviewId: string | undefined, onAccessRefused: () => void) {
  const navigate = useNavigate()
  const [record, setRecord] = useState<InterviewRecord>()
  const [loadError, setLoadError] = useState<string>()
  const [loading, setLoading] = useState(Boolean(interviewId))
  const [saving, setSaving] = useState(false)
  const [problem, setProblem] = useState<SaveProblem>()
  // The server's latest answer, ahead of the next render.
  const held = useRef<InterviewRecord | undefined>(undefined)
  // The interview that the address asks for. A late answer about another one changes nothing.
  const asked = useRef(interviewId)
  // The ID of a draft that this page created, whose address it opens itself.
  const created = useRef<string | undefined>(undefined)
  const writing = useRef(false)
  const reading = useRef<AbortController | undefined>(undefined)
  const mounted = useRef(true)
  const refused = useRef(onAccessRefused)
  refused.current = onAccessRefused

  const adopt = useCallback((next: InterviewRecord | undefined) => {
    held.current = next
    setRecord(next)
  }, [])

  const load = useCallback(
    async (id: string) => {
      reading.current?.abort()
      const controller = new AbortController()
      reading.current = controller
      setLoading(true)
      setLoadError(undefined)
      try {
        const next = await fetchInterview(workspace, id, controller.signal)
        if (controller.signal.aborted) return undefined
        adopt(next)
        return next
      } catch (error) {
        if (controller.signal.aborted) return undefined
        if (isAccessRefusal(error)) refused.current()
        setLoadError(errorMessage(error, 'The interview did not load.'))
        return undefined
      } finally {
        if (!controller.signal.aborted) setLoading(false)
      }
    },
    [adopt, workspace],
  )

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
      reading.current?.abort()
    }
  }, [])

  useEffect(() => {
    asked.current = interviewId
    // The address follows the first save, and that answer is already here.
    if (interviewId === held.current?.id) return
    reading.current?.abort()
    adopt(undefined)
    setProblem(undefined)
    setLoadError(undefined)
    setLoading(false)
    if (interviewId) void load(interviewId)
  }, [adopt, interviewId, load])

  /**
   * Saves one change and resolves to the acknowledged record, or to undefined.
   * A second change waits for its own act, and nothing here repeats a save.
   */
  const save = useCallback(
    async (next: InterviewState, entry: Entry): Promise<InterviewRecord | undefined> => {
      if (writing.current) return undefined
      const size = draftSizeProblem(next)
      if (size) {
        setProblem({ kind: 'failed', message: size, entry })
        return undefined
      }
      const base = held.current
      const scope = asked.current
      writing.current = true
      reading.current?.abort()
      setLoading(false)
      setSaving(true)
      setProblem(undefined)
      try {
        const saved = base
          ? await saveInterview(workspace, base.id, base.revision, next)
          : await createInterview(workspace, next)
        // The person can have opened another workspace or interview meanwhile.
        if (!mounted.current || asked.current !== scope || held.current !== base) return undefined
        adopt(saved)
        if (!base) {
          created.current = saved.id
          await navigate({
            to: '/w/$workspaceId/start',
            params: { workspaceId: workspace },
            search: { interview: saved.id },
            replace: true,
          })
        }
        return saved
      } catch (error) {
        if (!mounted.current || asked.current !== scope || held.current !== base) return undefined
        if (isAccessRefusal(error)) refused.current()
        const code = error instanceof InterviewRequestError ? error.code : undefined
        setProblem({
          kind: code === 'interview_conflict' ? 'conflict' : code === 'interview_built' ? 'built' : 'failed',
          message: errorMessage(error, 'The server gave no reason.'),
          entry,
        })
        return undefined
      } finally {
        writing.current = false
        if (mounted.current) setSaving(false)
      }
    },
    [adopt, navigate, workspace],
  )

  const reload = useCallback(async () => (held.current ? load(held.current.id) : undefined), [load])
  const clearProblem = useCallback(() => setProblem(undefined), [])

  return { record, created, loading, loadError, saving, problem, save, load, reload, clearProblem }
}

/** The server no longer lets this person use interviews here. */
export function isAccessRefusal(error: unknown) {
  return (
    error instanceof InterviewRequestError &&
    (error.status === 401 || error.status === 403 || error.code === 'workspace_not_found')
  )
}
