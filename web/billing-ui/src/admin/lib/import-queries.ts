import type { AdminClient } from "./api/client"
import type { AdminAPI } from "./api"
import {
  keepPreviousData,
  mutationOptions,
  queryOptions,
  type QueryClient,
} from "@tanstack/react-query"

import { collectCursorPages } from "#orck/admin/lib/api/client"
import type {
  ParkedFilters,
  ProposalFilters,
  ProviderCatalogFilters,
  PSPImportFilters,
  PSPImportRecordFilters,
} from "#orck/admin/lib/api/import-endpoints"
import type {
  CreatePSPImportParams,
  CreateProviderPriceParams,
  LinkPSPImportParams,
  PSPImport,
  PSPImportMapping,
} from "#orck/client/generated/wire"

// An import's job is running: its page polls.
export const importBusy = (status?: PSPImport["status"]) =>
  status === "pulling" || status === "applying"

// A busy job is read every 2 s at first, then less often the longer it has
// been busy here (a tenth of that time), up to every 30 s. A read that failed,
// its retries spent, stops the polling until something reads it again.
const POLL_MIN_MS = 2_000
const POLL_MAX_MS = 30_000
const busySince = new WeakMap<object, number>()
function pollWhileBusy(
  query: { state: { status: string } },
  imports: PSPImport[] = []
): number | false {
  if (!imports.some((i) => importBusy(i.status))) {
    busySince.delete(query)
    return false
  }
  if (query.state.status === "error") return false
  const since = busySince.get(query) ?? Date.now()
  busySince.set(query, since)
  return Math.min(POLL_MAX_MS, Math.max(POLL_MIN_MS, (Date.now() - since) / 10))
}
// A poll that failed reads again when the person comes back to the page.
const refetchFailed = (query: { state: { status: string } }) =>
  query.state.status === "error" ? ("always" as const) : true

const keysOf = (root: () => readonly string[]) => ({
  imports: () => [...root(), "psp-imports"] as const,
  import: (id: string) => [...root(), "psp-imports", id] as const,
  providerCatalog: () => [...root(), "provider-catalog"] as const,
  parked: () => [...root(), "parked"] as const,
  proposals: () => [...root(), "proposals"] as const,
  catalog: () => [...root(), "catalog"] as const,
  ops: () => [...root(), "ops"] as const,
  notifications: () => [...root(), "notifications"] as const,
})

export function createImportQueries(client: AdminClient, api: AdminAPI) {
  const { queryRoot } = client
  const importKeys = keysOf(queryRoot)
  // Mutations pin the merchant they started under, as createMutations does.
  const pinnedKeys = () => {
    const root = queryRoot()
    return keysOf(() => root)
  }

  const importQueries = {
    list: (filters: PSPImportFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...importKeys.imports(), "list", filters, limit, cursor],
        queryFn: ({ signal }) =>
          api.listPSPImports(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        refetchInterval: (query) =>
          pollWhileBusy(query, query.state.data?.data),
        refetchOnWindowFocus: refetchFailed,
        meta: { errorAction: "Load PSP imports" },
      }),
    // The PSP's newest import: whose rules a pull copies.
    latest: (psp: string) =>
      queryOptions({
        queryKey: [...importKeys.imports(), "latest", psp],
        queryFn: async ({ signal }) =>
          (await api.listPSPImports({ psp }, { limit: 1 }, signal)).data[0] ??
          null,
        enabled: Boolean(psp),
      }),
    detail: (id: string) =>
      queryOptions({
        queryKey: importKeys.import(id),
        queryFn: ({ signal }) => api.getPSPImport(id, signal),
        enabled: Boolean(id),
        refetchInterval: (query) =>
          pollWhileBusy(query, query.state.data && [query.state.data]),
        refetchOnWindowFocus: refetchFailed,
        meta: { errorAction: "Load PSP import" },
      }),
    // A change of the import's status reloads them: the records page
    // invalidates them when it sees one.
    records: (
      id: string,
      filters: PSPImportRecordFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [...importKeys.import(id), "records", filters, limit, cursor],
        queryFn: ({ signal }) =>
          api.listPSPImportRecords(id, filters, { limit, cursor }, signal),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load import records" },
      }),
    providerCatalog: (
      filters: ProviderCatalogFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [...importKeys.providerCatalog(), filters, limit, cursor],
        queryFn: ({ signal }) =>
          api.listProviderCatalog(filters, { limit, cursor }, signal),
        enabled: Boolean(filters.psp),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load provider prices" },
      }),
    // One observed price by its ref; the route has no ref filter and a PSP
    // has few prices.
    providerPrice: (psp: string, ref: string) =>
      queryOptions({
        queryKey: [...importKeys.providerCatalog(), "price", psp, ref],
        queryFn: async ({ signal }) =>
          (
            await collectCursorPages(
              (cursor) =>
                api.listProviderCatalog(
                  { psp, kind: "price" },
                  { limit: 500, cursor },
                  signal
                ),
              signal
            )
          ).find((o) => o.ref === ref) ?? null,
        enabled: Boolean(psp && ref),
        meta: { errorAction: "Load provider price" },
      }),
    parked: (filters: ParkedFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...importKeys.parked(), filters, limit, cursor],
        queryFn: ({ signal }) =>
          api.listParkedSubscriptions(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load parked subscriptions" },
      }),
    // Every listed proposal: the inbox groups and selects across pages.
    proposals: (filters: ProposalFilters) =>
      queryOptions({
        queryKey: [...importKeys.proposals(), filters],
        queryFn: ({ signal }) =>
          collectCursorPages(
            (cursor) =>
              api.listProposals(
                filters,
                filters.ids ? {} : { limit: 500, cursor },
                signal
              ),
            signal
          ),
        meta: { errorAction: "Load proposals" },
      }),
    customers: (ids: string[]) =>
      queryOptions({
        queryKey: [...queryRoot(), "customers", "ids", ids],
        queryFn: ({ signal }) => api.customersByIds(ids, signal),
        enabled: ids.length > 0,
      }),
  }

  const importMutations = {
    create: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: (params: CreatePSPImportParams) =>
          api.createPSPImport(params),
        onSuccess: () =>
          queryClient.invalidateQueries({ queryKey: keys.imports() }),
      })
    },
    link: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: ({
          id,
          params,
        }: {
          id: string
          params: LinkPSPImportParams
        }) => api.linkPSPImport(id, params),
        onSuccess: (_, { id }) =>
          queryClient.invalidateQueries({ queryKey: keys.import(id) }),
      })
    },
    apply: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: (id: string) => api.applyPSPImport(id),
        onSuccess: () =>
          queryClient.invalidateQueries({ queryKey: keys.imports() }),
      })
    },
    setMappings: () =>
      mutationOptions({
        mutationFn: (mappings: PSPImportMapping[]) =>
          api.setPSPImportMappings(mappings),
      }),
    // Mapping releases parks and resolves findings on the server.
    mapPrice: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: (params: CreateProviderPriceParams) =>
          api.createProviderPrice(params),
        onSuccess: () =>
          Promise.all(
            [
              keys.providerCatalog(),
              keys.parked(),
              keys.imports(),
              keys.catalog(),
              keys.ops(),
              keys.notifications(),
            ].map((queryKey) => queryClient.invalidateQueries({ queryKey }))
          ),
      })
    },
    // One approve or dismiss call; the inbox runs a listed set in batches
    // and reloads only when asked, so each row keeps its outcome.
    decide: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: ({
          action,
          ids,
          notes,
          key,
        }: {
          action: "approve" | "dismiss"
          ids: string[]
          notes: string
          key: string
        }) =>
          action === "approve"
            ? api.approveProposals(ids, notes, key)
            : api.dismissProposals(ids, notes),
        onSettled: () =>
          Promise.all(
            [keys.imports(), keys.ops(), keys.notifications()].map((queryKey) =>
              queryClient.invalidateQueries({ queryKey })
            )
          ),
      })
    },
    // dismissPrice ignores an unmapped price's finding: not ours.
    dismissPrice: (queryClient: QueryClient) => {
      const keys = pinnedKeys()
      return mutationOptions({
        mutationFn: ({ finding, notes }: { finding: string; notes: string }) =>
          api.resolveFinding(finding, "ignore", notes),
        onSuccess: () =>
          Promise.all(
            [keys.providerCatalog(), keys.ops(), keys.notifications()].map(
              (queryKey) => queryClient.invalidateQueries({ queryKey })
            )
          ),
      })
    },
  }

  return { importKeys, importQueries, importMutations }
}
