/**
 * Why a report is back in the Inbox, in words, for the Inbox row and the
 * header of the Inbox detail (component-feedback-reports invariant 33;
 * req-production-feedback AC-6.5; req-operator-next-action AC-2.12). It reads
 * the served `in_inbox_reason` alone and compares no times.
 *
 * - `reopened`: a new entry reopened the report.
 * - `came_back`: the problem was seen on a build with the fix. This is a past
 *   fact, so it can differ from the card's fix status, which follows the
 *   latest entry.
 * - `new`, a missing reason, and a reason this page does not know: '' so the
 *   row and the header keep their text. A raw reason value never prints.
 */
export function reportInboxReasonText(reason: string | undefined) {
  if (reason === 'reopened') return 'A new entry reopened this report.'
  if (reason === 'came_back') return 'The watcher saw this problem on a build with the fix.'
  return ''
}
