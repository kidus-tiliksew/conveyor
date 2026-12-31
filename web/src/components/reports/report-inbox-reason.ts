import type { FeedbackReport } from '../../lib/types'

/**
 * Whether Conveyor stopped the automatic fixes of an open report, from the
 * served flag alone. No date, fix status, policy, or count decides it.
 */
export function reportAutoFixPaused(report: Pick<FeedbackReport, 'state' | 'auto_fix_paused'>) {
  return report.state === 'open' && report.auto_fix_paused === true
}

/**
 * Why a report is back in the Inbox, in words, for the Inbox row and the
 * header of the Inbox detail (component-feedback-reports invariant 33). It
 * reads the served values alone and compares no times.
 *
 * - `reopened`: a new entry reopened the report.
 * - `came_back`: the problem was seen on a build with the fix. This is a past
 *   fact, so it can differ from the card's fix status, which follows the
 *   latest entry.
 * - `new`, a missing reason, and a reason this page does not know: no words, so
 *   the row and the header keep their text. A raw reason value never prints.
 *
 * A pause adds its sentence beside any reason, because a later reopening names
 * itself as the reason while the pause still waits for a person.
 */
export function reportInboxReasonText(report: Pick<FeedbackReport, 'state' | 'in_inbox_reason' | 'auto_fix_paused'>) {
  const sentences: string[] = []
  if (report.in_inbox_reason === 'reopened') sentences.push('A new entry reopened this report.')
  if (report.in_inbox_reason === 'came_back') sentences.push('The watcher saw this problem on a build with the fix.')
  if (reportAutoFixPaused(report)) sentences.push('Automatic fixes stopped. A person must review this report.')
  return sentences.join(' ')
}
