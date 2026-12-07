import type {
  ListPage,
  SetTaxProviderParams,
  TaxProviderConfig,
} from "@openrails/billing-ui/wire"

import type { AdminClient } from "./client"

export function createTaxProviderEndpoints(client: AdminClient) {
  const { api } = client

  const listTaxProviders = (signal?: AbortSignal) =>
    api<ListPage<TaxProviderConfig>>("/tax-providers", { signal })

  const setTaxProvider = (key: string, body: SetTaxProviderParams) =>
    api<TaxProviderConfig>(`/tax-providers/${encodeURIComponent(key)}`, {
      method: "PUT",
      body,
    })

  return {
    listTaxProviders,
    setTaxProvider,
  }
}
