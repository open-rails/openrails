import type { AdminClient, PageRequest } from "./client"
import type {
  CreateTaxRateParams,
  ListPage,
  TaxRate,
  UpdateTaxRateParams,
} from "@openrails/billing-ui/wire"

export interface TaxRateFilters {
  country?: string
  active?: boolean
}

export function createTaxRateEndpoints(client: AdminClient) {
  const { api } = client

  const listTaxRates = (
    filters: TaxRateFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<TaxRate>>("/tax-rates", {
      query: { ...filters, ...page },
      signal,
    })

  const getTaxRate = (id: string, signal?: AbortSignal) =>
    api<TaxRate>(`/tax-rates/${encodeURIComponent(id)}`, { signal })

  const createTaxRate = (body: CreateTaxRateParams, idempotencyKey?: string) =>
    api<TaxRate>("/tax-rates", {
      method: "POST",
      body,
      headers: {
        "Idempotency-Key": idempotencyKey ?? crypto.randomUUID(),
      },
    })

  const updateTaxRate = (id: string, body: UpdateTaxRateParams) =>
    api<TaxRate>(`/tax-rates/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  return {
    listTaxRates,
    getTaxRate,
    createTaxRate,
    updateTaxRate,
  }
}
