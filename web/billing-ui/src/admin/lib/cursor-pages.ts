// Paging state for a cursor list: the cursor of the page on screen, the page
// number, the rows per page, and moves. A cursor list has no total, so the
// pager offers first, previous and next, never a last page.
import * as React from "react"
import { useLocation, useSearchParams } from "#orck/admin/router"

export interface CursorPages {
  // cursor of the page on screen; "" is the first page.
  cursor: string
  // page is 0 on the first page.
  page: number
  size: number
  setSize: (size: number) => void
  next: (cursor: string) => void
  previous: () => void
  first: () => void
}

export const PAGE_SIZES = [25, 50, 100]

// shownRange is the "Showing 51–100" line for the rows on screen.
export function shownRange(page: number, size: number, rows: number): string {
  if (rows === 0) return "No rows"
  const start = page * size + 1
  return `Showing ${start}–${start + rows - 1}`
}

// useCursorPages keeps the position in component state: a new filter key or
// rows-per-page restarts at the first page.
export function useCursorPages(filter: string, defaultSize = 50): CursorPages {
  const [state, setState] = React.useState({
    filter,
    size: defaultSize,
    stack: [] as string[],
  })
  const stack = state.filter === filter ? state.stack : []
  const { size } = state
  return {
    cursor: stack.at(-1) ?? "",
    page: stack.length,
    size,
    setSize: (next) => setState({ filter, size: next, stack: [] }),
    next: (cursor) => setState({ filter, size, stack: [...stack, cursor] }),
    previous: () => setState({ filter, size, stack: stack.slice(0, -1) }),
    first: () => setState({ filter, size, stack: [] }),
  }
}

// useUrlCursor keeps the position in the URL: the page's cursor in `cursor`,
// rows per page in `limit`, the earlier cursors in the history entry, so Back
// and reload land on the same page. A link without that history goes
// Previous to the first page. Dropping `cursor` (a filter change) starts over.
// A second list on the page names its own key: `<key>_cursor`, `<key>_limit`.
export function useUrlCursor(defaultSize = 50, key = ""): CursorPages {
  const [params, setParams] = useSearchParams()
  const location = useLocation().state as Record<string, unknown> | null
  const cursorParam = key ? `${key}_cursor` : "cursor"
  const limitParam = key ? `${key}_limit` : "limit"
  const stateKey = key ? `${key}_cursors` : "cursors"
  const cursor = params.get(cursorParam) ?? ""
  const limit = Number(params.get(limitParam))
  const size = PAGE_SIZES.includes(limit) ? limit : defaultSize
  const earlier = (location?.[stateKey] as string[] | undefined) ?? []
  const go = (to: string, cursors: string[], nextSize = size) => {
    const p = new URLSearchParams(params)
    if (to) p.set(cursorParam, to)
    else p.delete(cursorParam)
    if (nextSize === defaultSize) p.delete(limitParam)
    else p.set(limitParam, String(nextSize))
    setParams(p, { state: { ...(location ?? {}), [stateKey]: cursors } })
  }
  return {
    cursor,
    page: cursor ? Math.max(earlier.length, 1) : 0,
    size,
    setSize: (next) => go("", [], next),
    next: (to) => go(to, [...earlier, cursor]),
    previous: () => go(earlier.at(-1) ?? "", earlier.slice(0, -1)),
    first: () => go("", []),
  }
}
