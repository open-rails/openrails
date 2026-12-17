// Client-side filtered cursor pagination over a cursor-paginated API endpoint.
// Encodes an exact match offset within the current server batch so pages never
// overflow pageSize, never skip or duplicate items across page boundaries, and
// never return an empty page with a bogus next_cursor.

const OFFSET_PREFIX = "offset:"

export interface FilteredCursor {
  apiCursor: string | undefined
  skip: number
}

export function parseFilteredCursor(cursor: string | undefined): FilteredCursor {
  if (!cursor) return { apiCursor: undefined, skip: 0 }
  if (cursor.startsWith(OFFSET_PREFIX)) {
    const rest = cursor.slice(OFFSET_PREFIX.length)
    const sep = rest.indexOf("|")
    if (sep >= 0) {
      const skip = Number(rest.slice(0, sep))
      const raw = rest.slice(sep + 1)
      if (Number.isInteger(skip) && skip >= 0) {
        return { apiCursor: raw || undefined, skip }
      }
    }
  }
  return { apiCursor: cursor, skip: 0 }
}

export function encodeFilteredCursor(
  apiCursor: string | undefined,
  skip: number
): string {
  if (skip <= 0 && apiCursor) return apiCursor
  return `${OFFSET_PREFIX}${skip}|${apiCursor ?? ""}`
}

export interface ScanFilteredPageOptions {
  pageSize: number
  cursor?: string
  batchLimit?: number
  maxScans?: number
}

export interface ScannedPage<T> {
  data: T[]
  next_cursor: string | null
  // partial: the scan stopped at maxScans before the server ran out, so
  // later records were not checked; next_cursor continues from there.
  partial?: boolean
}

// scanFilteredPage scans server pages in fixed batchLimit chunks until it has
// collected pageSize matching rows AND confirmed whether at least one more
// matching row exists (so next_cursor is exact and never bogus on empty pages).
export async function scanFilteredPage<T>(
  fetchPage: (
    limit: number,
    cursor: string | undefined
  ) => Promise<{ data: T[]; next_cursor?: string | null }>,
  predicate: (item: T) => boolean,
  {
    pageSize,
    cursor,
    batchLimit = Math.max(pageSize * 2, 100),
    maxScans = 20,
  }: ScanFilteredPageOptions
): Promise<ScannedPage<T>> {
  const matched: T[] = []
  let { apiCursor, skip } = parseFilteredCursor(cursor)
  let nextCursor: string | null = null

  for (let scan = 0; scan < maxScans; scan++) {
    const batchStartCursor = apiCursor
    const page = await fetchPage(batchLimit, apiCursor)
    let matchesInBatch = 0
    let foundOverflow = false

    for (const item of page.data) {
      if (!predicate(item)) continue
      if (skip > 0) {
        skip--
        matchesInBatch++
        continue
      }
      if (matched.length < pageSize) {
        matched.push(item)
        matchesInBatch++
      } else {
        // Confirmed a (pageSize + 1)-th match at this exact position.
        nextCursor = encodeFilteredCursor(batchStartCursor, matchesInBatch)
        foundOverflow = true
        break
      }
    }

    if (foundOverflow) {
      return { data: matched, next_cursor: nextCursor }
    }

    skip = 0
    const serverNext = page.next_cursor ?? null
    if (!serverNext || page.data.length === 0) {
      return { data: matched, next_cursor: null }
    }
    apiCursor = serverNext
  }

  // Reached maxScans without exhausting the server: say so, and continue
  // from where the scan stopped, even when nothing matched yet.
  return { data: matched, next_cursor: apiCursor ?? null, partial: true }
}
