import { actorName } from '../../lib/utils'
import { documentMatchesQuery } from './document-search'
import { compareDocuments, compareDocumentText, type DocumentSort, type DocumentSortDirection } from './document-sort'

interface CategorizedDocument {
  id: string
  title: string
  category: string
  created_at: string
  updated_at: string
}

const uncategorizedLabel = 'Uncategorized'

// Letter case is ignored, and documents with no category always come last.
// Two spellings that differ only in case stay separate groups, so the raw
// values break the tie and the order does not depend on the server's order.
function compareCategories(left: string, right: string) {
  if (!left || !right) return Number(!left) - Number(!right)
  return compareDocumentText(left, right) || (left < right ? -1 : left > right ? 1 : 0)
}

// The tree groups of one document kind. A group with no match is left out.
export function groupDocumentsByCategory<T>(
  items: T[],
  documentOf: (item: T) => CategorizedDocument,
  query: string,
  sort: DocumentSort,
  direction: DocumentSortDirection,
) {
  const groups = new Map<string, T[]>()
  for (const item of items) {
    const document = documentOf(item)
    if (!documentMatchesQuery(document, query)) continue
    const members = groups.get(document.category)
    if (members) members.push(item)
    else groups.set(document.category, [item])
  }
  return [...groups]
    .sort(([left], [right]) => compareCategories(left, right))
    .map(([category, members]) => ({
      category,
      label: category || uncategorizedLabel,
      items: members.sort((left, right) => compareDocuments(documentOf(left), documentOf(right), sort, direction)),
    }))
}

// The categories already in use, offered as suggestions when one is changed.
export function documentCategories(documents: Array<{ category: string }>) {
  return [...new Set(documents.map((document) => document.category).filter(Boolean))].sort(compareCategories)
}

// One history line for a category change event: old value, new value, actor.
export function categoryChangeSummary(
  payload: Record<string, unknown> | null,
  members: Parameters<typeof actorName>[1],
) {
  const label = (value: unknown) => (typeof value === 'string' && value ? value : uncategorizedLabel)
  const actor = actorName(String(payload?.changed_by ?? ''), members)
  return `${label(payload?.old_category)} → ${label(payload?.new_category)} · by ${actor}`
}
