import type { AdminClient, PageRequest } from "./client"

import type {
  BillingImportResult,
  CreatePSPImportParams,
  CreateProviderPriceParams,
  Customer,
  DeclaredBilling,
  LinkPSPImportParams,
  ListPage,
  PSPImport,
  PSPImportPlan,
  PSPImportRecord,
  Price,
  ProviderCatalogPrice,
  ProviderRead,
  ProviderReadRequest,
  CreateProviderReadParams,
} from "@openrails/billing-ui/wire"

export interface PSPImportFilters {
  // A PSP's id or key.
  psp?: string
}

export interface PSPImportRecordFilters {
  status?: PSPImportRecord["status"]
  kind?: PSPImportRecord["kind"]
}

// One PSP's prices, read from the provider on each call.
export interface ProviderCatalogFilters {
  psp: string
  mapped?: boolean
}

// PSP imports and the PSPs' own prices: the pull and its mapping.
export function createImportEndpoints(client: AdminClient) {
  const { api } = client

  const previewBillingImport = (book: DeclaredBilling) =>
    api<BillingImportResult>("/billing-import/preview", {
      method: "POST",
      body: book,
    })

  const applyBillingImport = (book: DeclaredBilling) =>
    api<BillingImportResult>("/billing-import", {
      method: "POST",
      body: book,
    })

  const listPSPImports = (
    filters: PSPImportFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PSPImport>>("/psp-imports", {
      query: { ...filters, ...page },
      signal,
    })

  const getPSPImport = (id: string, signal?: AbortSignal) =>
    api<PSPImport>(`/psp-imports/${encodeURIComponent(id)}`, {
      signal,
    })

  // createPSPImport queues a manual pull; the server picks its rules.
  const createPSPImport = (params: CreatePSPImportParams) =>
    api<PSPImport>("/psp-imports", { method: "POST", body: params })

  const listPSPImportRecords = (
    id: string,
    filters: PSPImportRecordFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PSPImportRecord>>(
      `/psp-imports/${encodeURIComponent(id)}/records`,
      { query: { ...filters, ...page }, signal }
    )

  // linkPSPImport stores links and price picks, then decides every record not
  // yet landed again; empty params only re-link.
  const linkPSPImport = (id: string, params: LinkPSPImportParams) =>
    api<PSPImport>(`/psp-imports/${encodeURIComponent(id)}/link`, {
      method: "POST",
      body: params,
    })

  // applyPSPImport queues the landing of the linked records.
  const applyPSPImport = (id: string) =>
    api<PSPImport>(`/psp-imports/${encodeURIComponent(id)}/apply`, {
      method: "POST",
    })

  // listPSPImportPlans is the plans an import's subscriptions name, from
  // what it staged.
  const listPSPImportPlans = (
    id: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PSPImportPlan>>(
      `/psp-imports/${encodeURIComponent(id)}/plans`,
      { query: { ...page }, signal }
    )

  // listProviderCatalog reads the PSP's prices from its provider now.
  const listProviderCatalog = (
    filters: ProviderCatalogFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<ProviderCatalogPrice>>("/provider-catalog", {
      query: { ...filters, ...page },
      signal,
    })

  const createProviderPrice = (params: CreateProviderPriceParams) =>
    api<Price>("/provider-prices", { method: "POST", body: params })

  // listProviderReads is how far each PSP is read at its provider.
  const listProviderReads = (signal?: AbortSignal) =>
    api<ListPage<ProviderRead>>("/provider-reads", { signal })

  // createProviderRead is Read now: subscriptions or customers named, or a window
  // of transactions; the whole account is a new import.
  const createProviderRead = (params: CreateProviderReadParams) =>
    api<ProviderReadRequest>("/provider-reads", {
      method: "POST",
      body: params,
    })

  // customersByIds reads named customers: only those with billing rows exist.
  const customersByIds = (ids: string[], signal?: AbortSignal) =>
    api<ListPage<Customer>>("/customers", {
      query: { ids: ids.join(",") },
      signal,
    })

  return {
    previewBillingImport,
    applyBillingImport,
    listPSPImports,
    getPSPImport,
    createPSPImport,
    listPSPImportRecords,
    linkPSPImport,
    applyPSPImport,
    listPSPImportPlans,
    listProviderCatalog,
    createProviderPrice,
    listProviderReads,
    createProviderRead,
    customersByIds,
  }
}
