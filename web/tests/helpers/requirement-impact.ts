import type { RequirementInsightDocuments } from '../../src/lib/types'

/** What GET /v1/requirements/{id}/insights/documents answers when nothing names the requirement. */
export const noInsightDocuments: RequirementInsightDocuments = {
  designs: [],
  decisions: [],
  acceptance_criteria: [],
  cited_count: 0,
  total: 0,
}
