import { ApiError, type ApiErrorBody } from "#orba/lib/api/client"
import type {
  MetricsBatchAnswer,
  MetricsBatchParams,
  MetricsPage,
  MetricsPageAnswer,
  MetricsResult,
  QueryMetricsParams,
} from "#orba/lib/api/metrics"

// The most queries one batch asks (POST /v1/metrics/batch).
const MAX_BATCH = 256

type Batch = (
  params: MetricsBatchParams,
  answer: (line: MetricsBatchAnswer) => void
) => Promise<void>

interface Waiting<T> {
  resolve(value: T): void
  reject(error: unknown): void
}

interface Group {
  page?: MetricsPage
  queries: (Waiting<MetricsResult> & { query: QueryMetricsParams })[]
  pages: Waiting<MetricsPageAnswer>[]
}

// A refused line's error, as a refused request's would be.
function refusal(line: MetricsBatchAnswer): ApiError {
  const code = line.error?.code
  const status =
    code === "service_unavailable"
      ? 503
      : code === "event_store_required"
        ? 409
        : code === "internal_error"
          ? 500
          : 400
  return new ApiError(
    status,
    { error: (line.error ?? undefined) as ApiErrorBody["error"] },
    "metrics read failed"
  )
}

/**
 * Metrics reads asked in one task go out together: one batch per page, its
 * page settled first, each read answered by its own line as it arrives.
 */
export function createMetricsBatcher(batch: Batch) {
  let groups = new Map<string, Group>()
  let scheduled = false
  const group = (page?: MetricsPage) => {
    const key = JSON.stringify(page ?? null)
    let found = groups.get(key)
    if (!found) {
      found = { page, queries: [], pages: [] }
      groups.set(key, found)
    }
    if (!scheduled) {
      scheduled = true
      setTimeout(flush, 0)
    }
    return found
  }
  function flush() {
    scheduled = false
    const ready = groups
    groups = new Map()
    for (const g of ready.values()) {
      if (g.queries.length === 0) void send(g.page, [], g.pages)
      for (let i = 0; i < g.queries.length; i += MAX_BATCH)
        void send(
          g.page,
          g.queries.slice(i, i + MAX_BATCH),
          i === 0 ? g.pages : []
        )
    }
  }
  async function send(
    page: MetricsPage | undefined,
    queries: Group["queries"],
    pages: Group["pages"]
  ) {
    const open = new Map(queries.map((q, i) => [String(i), q]))
    let settled = false
    try {
      await batch(
        {
          page: page ?? null,
          queries: queries.map((q, i) => ({ id: String(i), query: q.query })),
        },
        (line) => {
          if (line.page) {
            settled = true
            for (const p of pages) p.resolve(line.page)
            return
          }
          const waiting = line.id === null ? undefined : open.get(line.id)
          if (!waiting) return
          open.delete(line.id!)
          if (line.result)
            waiting.resolve(line.result as unknown as MetricsResult)
          else waiting.reject(refusal(line))
        }
      )
    } catch (error) {
      for (const q of open.values()) q.reject(error)
      if (!settled) for (const p of pages) p.reject(error)
      return
    }
    // An answer the stream ended without is an unanswered request.
    const lost = new ApiError(0, null, "metrics batch ended early")
    for (const q of open.values()) q.reject(lost)
    if (!settled) for (const p of pages) p.reject(lost)
  }
  return {
    /** query's result, read in the next batch of page's reads. */
    query: (query: QueryMetricsParams, page?: MetricsPage) =>
      new Promise<MetricsResult>((resolve, reject) =>
        group(page).queries.push({ query, resolve, reject })
      ),
    /** page as the server settles it, beside its reads. */
    page: (page: MetricsPage) =>
      new Promise<MetricsPageAnswer>((resolve, reject) =>
        group(page).pages.push({ resolve, reject })
      ),
  }
}
