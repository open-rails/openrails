import type { AdminClient } from "./client"
import type {
  ConvertDuplicateResolutionToRefundParams,
  DuplicateResolution,
  DuplicateResolutionRefundResult,
  ListPage,
} from "#orck/wire"

export interface DuplicateResolutionFilters {
  customer_id?: string
  incident_id?: string
  status?: string
  limit?: number
  cursor?: string
}

export function createDuplicateResolutionEndpoints(client: AdminClient) {
  const { api } = client

  const listDuplicateResolutions = (
    filters: DuplicateResolutionFilters = {},
    signal?: AbortSignal
  ) =>
    api<ListPage<DuplicateResolution>>("/duplicate-resolutions", {
      query: {
        customer_id: filters.customer_id,
        incident_id: filters.incident_id,
        status: filters.status,
        limit: filters.limit,
        cursor: filters.cursor,
      },
      signal,
    })

  const getDuplicateResolution = (id: string, signal?: AbortSignal) =>
    api<DuplicateResolution>(
      `/duplicate-resolutions/${encodeURIComponent(id)}`,
      { signal }
    )

  const convertDuplicateResolutionToRefund = (
    id: string,
    body: ConvertDuplicateResolutionToRefundParams,
    idempotencyKey: string
  ) =>
    api<DuplicateResolutionRefundResult>(
      `/duplicate-resolutions/${encodeURIComponent(id)}/convert-to-refund`,
      {
        method: "POST",
        headers: { "Idempotency-Key": idempotencyKey },
        body,
      }
    )

  return {
    listDuplicateResolutions,
    getDuplicateResolution,
    convertDuplicateResolutionToRefund,
  }
}
