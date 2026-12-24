import type { Request, Route } from '@playwright/test'

// The two Board reads as the server answers them: all seven columns from
// `GET /v1/board/lanes`, and one column's page from
// `GET /v1/board/lanes/{lane}`. A spec names the column of every card itself,
// so nothing here works out a column, sorts rows, or removes a wrong one. The
// mock records requests, holds them, and injects failures.

export const boardLaneNames = ['triage', 'spec', 'implement', 'verify', 'review', 'merge', 'done'] as const
export type BoardLaneName = (typeof boardLaneNames)[number]

export type BoardLaneRows = Partial<Record<BoardLaneName, readonly unknown[]>>

// One read that the Board sent. lane is '' for the read of all columns.
export type BoardLaneRead = {
  lane: BoardLaneName | ''
  workspace: string
  params: URLSearchParams
  limit: number
  // null when the request named no offset.
  offset: string | null
  tag: string | undefined
}

const boardPath = '/v1/board/lanes'

export function isBoardLanePath(path: string) {
  return path === boardPath || path.startsWith(`${boardPath}/`)
}

export function boardLaneRead(request: Request): BoardLaneRead {
  const url = new URL(request.url())
  return {
    lane: url.pathname.slice(boardPath.length + 1) as BoardLaneRead['lane'],
    workspace: url.searchParams.get('workspace_id') ?? '',
    params: url.searchParams,
    limit: Number(url.searchParams.get('limit') ?? 30),
    offset: url.searchParams.get('offset'),
    tag: request.headers()['if-none-match'],
  }
}

// One page with the server's bounds: an offset past the end returns no rows and
// the true total.
function page(rows: readonly unknown[], limit: number, offset: number) {
  return { items: rows.slice(offset, offset + limit), total: rows.length, limit, offset }
}

/** Answers either Board read from rows that the spec placed in their columns. */
export function fulfillBoardLanes(route: Route, rows: BoardLaneRows = {}, etag?: string) {
  const { lane, params, limit, offset, tag } = boardLaneRead(route.request())
  // The server refuses these requests, so a spec that sends one must fail.
  if (params.has('since') || (lane === '' && offset !== null) || limit < 1 || limit > 200) {
    return route.fulfill({ status: 400, body: 'the board read refused a parameter' })
  }
  if (lane !== '' && !boardLaneNames.includes(lane)) {
    return route.fulfill({
      status: 400,
      body: 'lane must be triage, spec, implement, verify, review, merge, or done',
    })
  }
  const headers: Record<string, string> = etag === undefined ? {} : { ETag: etag }
  if (lane === '') {
    if (etag !== undefined && tag === etag) return route.fulfill({ status: 304, headers })
    const lanes = Object.fromEntries(boardLaneNames.map((name) => [name, page(rows[name] ?? [], limit, 0)]))
    return route.fulfill({ json: { lanes }, headers })
  }
  const body = page(rows[lane] ?? [], limit, Number(offset ?? 0))
  return route.fulfill({
    json: body,
    headers: {
      ...headers,
      'X-Conveyor-Total': String(body.total),
      'X-Conveyor-Limit': String(body.limit),
      'X-Conveyor-Offset': String(body.offset),
    },
  })
}
