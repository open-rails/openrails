import type { AdminClient } from "./api/client"
import type { AdminAPI } from "./api"
import { keepPreviousData, queryOptions } from "@tanstack/react-query"
import { collectCursorPages } from "#orba/lib/api/client"

import type { ListPage } from "#orck/wire"
import {
  PAGE_MAX,
  type AttemptFilters,
  type CustomerFilter,
  type CycleFilters,
  type DisputeFilters,
  type IncidentFilter,
  type PaymentFilters,
  type PendingActionsQuery,
  type SubscriptionFilters,
} from "#orba/lib/api/endpoints"
import type {
  CustomerDiscountFilters,
  DiscountCodeFilters,
  DiscountFilters,
} from "#orba/lib/api/discount-endpoints"
import type { CreditNoteFilters } from "#orba/lib/api/credit-note-endpoints"
import type { DuplicateResolutionFilters } from "#orba/lib/api/duplicate-resolution-endpoints"
import {
  type MetricsPage,
  type QueryMetricsParams,
} from "#orba/lib/api/metrics"
import { createMetricsBatcher } from "#orba/lib/metrics-batch"

import type { IncidentGauges } from "#orba/lib/api/types"

// Complete collections are explicit: selectors need every eligible record,
// while catalog screens fetch only their visible page.
export async function collectPages<T>(
  loadPage: (
    cursor: string | undefined,
    signal?: AbortSignal
  ) => Promise<ListPage<T>>,
  signal?: AbortSignal
): Promise<ListPage<T>> {
  const data = await collectCursorPages(
    (cursor) => loadPage(cursor, signal),
    signal
  )
  return { data, has_more: false, next_cursor: null }
}

// BELL_PAGE is how many incidents the bell reads.
const BELL_PAGE = 100
// Slow-changing reference and configuration data: mutations invalidate these
// query keys explicitly, so longer staleTime avoids redundant refetches on
// every route transition.
const CATALOG_STALE_MS = 2 * 60_000
const CONFIG_STALE_MS = 5 * 60_000

type MerchantRoot = readonly string[]

// One vocabulary of merchant-scoped keys, bound to a root that is either read
// live or pinned once. Nothing below reaches for the selected merchant itself.
const buildQueryKeys = (root: () => MerchantRoot) => ({
  merchant: () => root(),
  customers: () => [...root(), "customers"] as const,
  customer: (id: string) => [...root(), "customers", id] as const,
  subscriptions: () => [...root(), "subscriptions"] as const,
  subscription: (id: string) => [...root(), "subscriptions", id] as const,
  payments: () => [...root(), "payments"] as const,
  payment: (id: string) => [...root(), "payments", id] as const,
  disputes: () => [...root(), "disputes"] as const,
  dispute: (id: string) => [...root(), "disputes", id] as const,
  attempts: () => [...root(), "payment-attempts"] as const,
  cycles: () => [...root(), "renewals"] as const,
  catalog: () => [...root(), "catalog"] as const,
  discounts: () => [...root(), "catalog", "discounts"] as const,
  discountCodes: () => [...root(), "catalog", "discount-codes"] as const,
  usageMeters: () => [...root(), "catalog", "meters"] as const,
  usageMeter: (key: string) => [...root(), "catalog", "meters", key] as const,
  creditNotes: () => [...root(), "credit-notes"] as const,
  duplicateResolutions: () => [...root(), "duplicate-resolutions"] as const,
  invoices: () => [...root(), "invoices"] as const,
  settings: () => [...root(), "settings"] as const,
  taxProviders: () => [...root(), "settings", "tax-providers"] as const,
  ops: () => [...root(), "ops"] as const,
  dashboard: () => [...root(), "dashboard"] as const,
  notifications: () => [...root(), "notifications"] as const,
})

export type MerchantQueryKeys = ReturnType<typeof buildQueryKeys>

const queryErrorMeta = (errorAction?: string) =>
  errorAction ? { errorAction } : undefined
export function createQueries(client: AdminClient, api: AdminAPI) {
  const { queryRoot } = client
  const {
    getCatalogDocument,
    listUnits,
    getCustomer,
    listCustomerChanges,
    getMerchantConfiguration,
    getMerchantControls,
    getPayment,
    listDisputes,
    getDispute,
    getPaymentAttempt,
    getPrice,
    getPriceHistory,
    getProduct,
    getRenewal,
    getSubscription,
    getDunningPlan,
    getSubscriptionHistory,
    getSubscriptionExplain,
    getUsageMeter,
    listCustomerEntitlements,
    listCustomerPaymentMethods,
    listCustomerProductAccess,
    listCustomers,
    listSharedCards,
    listIncidents,
    getIncident,
    listIncidentItems,
    getPendingActions,
    listPaymentAttempts,
    listPSPs,
    listCardVaults,
    listCardVaultStats,
    listConnections,
    listRails,
    previewPSPRouting,
    listPayments,
    listPrices,
    listProducts,
    listRenewals,
    listPriceMigrations,
    listSubscriptionChangeOptions,
    listSubscriptions,
    listUsageMeters,
    getAdminAccess,
    getConfig,
    getDashboard,
    getMetricsSchema,
    metricsQuery,
    metricsBatch,
    listDisputePrograms,
    getRevenueReport,
    listDiscounts,
    getDiscount,
    listDiscountCodes,
    listCustomerDiscounts,
    listDuplicateResolutions,
    getDuplicateResolution,
    listCreditNotes,
    getCreditNote,
    listTaxProviders,
  } = api
  // A page's metrics reads asked together go in one batch.
  const metricsBatcher = createMetricsBatcher((params, answer) =>
    metricsBatch(params, answer)
  )

  const currentMerchantRoot = queryRoot

  // Read keys belong to this instance and selected merchant.
  const queryKeys: MerchantQueryKeys = buildQueryKeys(currentMerchantRoot)

  // Pinned keys: the selected merchant is read once, here. Keys derived from the
  // result name that merchant forever, so work started under one merchant can
  // never invalidate under another that the operator selected while it ran.
  const merchantQueryKeys = (): MerchantQueryKeys => {
    const root = currentMerchantRoot()
    return buildQueryKeys(() => root)
  }

  const adminQueries = {
    customers: (filter: CustomerFilter, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [...queryKeys.customers(), { ...filter, limit, cursor }],
        queryFn: ({ signal }) => listCustomers(filter, limit, cursor, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load customers" },
      }),
    // sharedCards pages the cards two or more subscribed customers hold;
    // customer_id keeps one customer's.
    sharedCards: (
      filter: { customer_id?: string },
      limit: number,
      cursor: string
    ) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customers(),
          "shared-cards",
          { ...filter, limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listSharedCards(filter, limit, cursor || undefined, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load shared cards" },
      }),
    customer: (id: string) =>
      queryOptions({
        queryKey: queryKeys.customer(id),
        queryFn: ({ signal }) => getCustomer(id, signal),
        enabled: Boolean(id),
      }),
    // The latest changes of the customer's own terms, limits and usage
    // suspension.
    customerChanges: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.customer(id), "changes"],
        queryFn: ({ signal }) => listCustomerChanges(id, { limit: 20 }, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load customer changes" },
      }),
    // One page of each of a customer's lists, for the customer page.
    customerSubscriptions: (id: string, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(id),
          "subscriptions",
          { limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listSubscriptions(
            { customer_id: id, sort: "started_at" },
            limit,
            cursor || undefined,
            signal
          ),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load subscriptions" },
      }),
    customerPayments: (id: string, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [...queryKeys.customer(id), "payments", { limit, cursor }],
        queryFn: ({ signal }) =>
          listPayments(
            { customer_id: id },
            { limit, cursor: cursor || undefined },
            signal
          ),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load payments" },
      }),
    customerPaymentMethodsPage: (id: string, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(id),
          "payment-methods",
          { limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listCustomerPaymentMethods(
            id,
            { limit, cursor: cursor || undefined },
            signal
          ),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load payment methods" },
      }),
    customerEntitlements: (id: string, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(id),
          "entitlements",
          { limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listCustomerEntitlements(
            id,
            { limit, cursor: cursor || undefined },
            signal
          ),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load entitlements" },
      }),
    customerProductAccess: (id: string, limit: number, cursor: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(id),
          "product-access",
          { limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listCustomerProductAccess(
            id,
            { limit, cursor: cursor || undefined },
            signal
          ),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load product access" },
      }),
    subscriptions: (
      filters: SubscriptionFilters,
      limit: number,
      cursor: string
    ) =>
      queryOptions({
        queryKey: [...queryKeys.subscriptions(), { filters, limit, cursor }],
        queryFn: ({ signal }) =>
          listSubscriptions(filters, limit, cursor || undefined, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load subscriptions" },
      }),
    subscription: (id: string) =>
      queryOptions({
        queryKey: queryKeys.subscription(id),
        queryFn: ({ signal }) => getSubscription(id, signal),
        enabled: Boolean(id),
      }),
    // The resumed backlog as the daily budget will take it.
    dunningPlan: () =>
      queryOptions({
        queryKey: [...queryKeys.subscriptions(), "dunning-plan"],
        queryFn: ({ signal }) => getDunningPlan(signal),
        meta: { errorAction: "Load the dunning plan" },
      }),
    // The prices staff can change the subscription to; a refusal says why
    // it cannot change.
    subscriptionChangeOptions: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.subscription(id), "change-options"],
        queryFn: ({ signal }) => listSubscriptionChangeOptions(id, signal),
        // A change invalidates the subscription; a detail view re-read
        // within a minute reuses the previews.
        staleTime: 60_000,
      }),
    // Every saved method: pickers must offer all of them.
    customerPaymentMethods: (customerId?: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(customerId ?? "unselected"),
          "payment-methods",
        ],
        queryFn: ({ signal }) =>
          collectCursorPages(
            (cursor) =>
              listCustomerPaymentMethods(
                customerId!,
                { limit: 100, cursor },
                signal
              ),
            signal
          ),
        enabled: Boolean(customerId),
      }),
    payments: (filters: PaymentFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.payments(), { filters, limit, cursor }],
        queryFn: ({ signal }) =>
          listPayments(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load payments" },
      }),
    // The payments of ids in one request: ids take no page or filter.
    paymentsByIds: (ids: string[]) =>
      queryOptions({
        queryKey: [...queryKeys.payments(), "ids", ids],
        queryFn: ({ signal }) =>
          listPayments({ ids: ids.join(",") }, {}, signal),
        enabled: ids.length > 0,
        meta: { errorAction: "Load payments" },
      }),
    payment: (id: string) =>
      queryOptions({
        queryKey: queryKeys.payment(id),
        queryFn: ({ signal }) => getPayment(id, signal),
        enabled: Boolean(id),
      }),
    disputes: (filters: DisputeFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.disputes(), { filters, limit, cursor }],
        queryFn: ({ signal }) =>
          listDisputes(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load disputes" },
      }),
    dispute: (id: string) =>
      queryOptions({
        queryKey: queryKeys.dispute(id),
        queryFn: ({ signal }) => getDispute(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load dispute" },
      }),
    attempts: (filters: AttemptFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.attempts(), { filters, limit, cursor }],
        queryFn: ({ signal }) =>
          listPaymentAttempts(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load payment attempts" },
      }),
    attempt: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.attempts(), id],
        queryFn: ({ signal }) => getPaymentAttempt(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load payment attempt" },
      }),
    cycles: (filters: CycleFilters, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.cycles(), { filters, limit, cursor }],
        queryFn: ({ signal }) =>
          listRenewals(filters, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load renewals" },
      }),
    subscriptionHistory: (id: string, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.subscriptions(), id, "history", { limit, cursor }],
        queryFn: ({ signal }) =>
          getSubscriptionHistory(id, { limit, cursor }, signal),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load subscription history" },
      }),
    subscriptionExplain: (id: string, enabled = false) =>
      queryOptions({
        queryKey: [...queryKeys.subscription(id), "explain"],
        queryFn: ({ signal }) => getSubscriptionExplain(id, signal),
        enabled: Boolean(id) && enabled,
        meta: { errorAction: "Load causal proof" },
      }),
    cycle: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.cycles(), id],
        queryFn: ({ signal }) => getRenewal(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load renewal" },
      }),
    products: (
      options: { limit?: number; cursor?: string; errorAction?: string } = {}
    ) => {
      const { limit = 100, cursor, errorAction } = options
      return queryOptions({
        queryKey: [...queryKeys.catalog(), "products", { limit, cursor }],
        queryFn: ({ signal }) => listProducts(limit, cursor, undefined, signal),
        placeholderData: keepPreviousData,
        meta: queryErrorMeta(errorAction),
      })
    },
    allProducts: (options: { errorAction?: string } = {}) =>
      queryOptions({
        queryKey: [...queryKeys.catalog(), "products", "all"],
        queryFn: ({ signal }) =>
          collectPages(
            (cursor, signal) =>
              listProducts(PAGE_MAX, cursor, undefined, signal),
            signal
          ),
        staleTime: CATALOG_STALE_MS,
        meta: queryErrorMeta(options.errorAction),
      }),
    prices: (
      options: {
        productId?: string
        limit?: number
        cursor?: string
        errorAction?: string
      } = {}
    ) => {
      const { productId, limit = 100, cursor, errorAction } = options
      return queryOptions({
        queryKey: [
          ...queryKeys.catalog(),
          "prices",
          { productId, limit, cursor },
        ],
        queryFn: ({ signal }) => listPrices(limit, cursor, productId, signal),
        placeholderData: keepPreviousData,
        meta: queryErrorMeta(errorAction),
      })
    },
    allPrices: (options: { productId?: string; errorAction?: string } = {}) =>
      queryOptions({
        queryKey: [
          ...queryKeys.catalog(),
          "prices",
          "all",
          { productId: options.productId },
        ],
        queryFn: ({ signal }) =>
          collectPages(
            (cursor, signal) =>
              listPrices(PAGE_MAX, cursor, options.productId, signal),
            signal
          ),
        staleTime: CATALOG_STALE_MS,
        meta: queryErrorMeta(options.errorAction),
      }),
    units: () =>
      queryOptions({
        queryKey: [...queryKeys.catalog(), "units"],
        queryFn: ({ signal }) => listUnits(signal).then((page) => page.data),
        staleTime: CATALOG_STALE_MS,
        meta: { errorAction: "Load the merchant's units" },
      }),
    catalogDocument: () =>
      queryOptions({
        queryKey: [...queryKeys.catalog(), "document"],
        queryFn: ({ signal }) => getCatalogDocument(signal),
        meta: { errorAction: "Load the catalog document" },
      }),
    price: (
      id: string,
      options: { verify?: boolean; errorAction?: string } = {}
    ) => {
      const { verify = false, errorAction } = options
      return queryOptions({
        queryKey: [...queryKeys.catalog(), "prices", id, { verify }],
        queryFn: ({ signal }) => getPrice(id, verify, signal),
        enabled: Boolean(id),
        placeholderData: keepPreviousData,
        meta: queryErrorMeta(errorAction),
      })
    },
    product: (id?: string) =>
      queryOptions({
        queryKey: [...queryKeys.catalog(), "products", id ?? "unselected"],
        queryFn: ({ signal }) => getProduct(id!, signal),
        enabled: Boolean(id),
      }),
    priceHistory: (priceId?: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.catalog(),
          "prices",
          "history",
          priceId ?? "unselected",
        ],
        queryFn: ({ signal }) => getPriceHistory(priceId!, signal),
        enabled: Boolean(priceId),
      }),
    priceMigrations: (productKey?: string, priceKey?: string, limit = 5) =>
      queryOptions({
        queryKey: [
          ...queryKeys.catalog(),
          "price-migrations",
          { productKey, priceKey, limit },
        ],
        queryFn: ({ signal }) =>
          listPriceMigrations(productKey!, priceKey!, limit, signal),
        enabled: Boolean(productKey && priceKey),
      }),
    pspRouting: (priceId: string) =>
      queryOptions({
        queryKey: [...queryKeys.catalog(), "prices", priceId, "routing"],
        queryFn: ({ signal }) =>
          previewPSPRouting({ price_id: priceId }, signal),
        enabled: Boolean(priceId),
        meta: { errorAction: "Check purchase readiness" },
      }),
    usageMeters: (limit = 200, cursor?: string) =>
      queryOptions({
        queryKey: [...queryKeys.usageMeters(), { limit, cursor }],
        queryFn: ({ signal }) => listUsageMeters(limit, cursor, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load usage meters" },
      }),
    allUsageMeters: () =>
      queryOptions({
        queryKey: [...queryKeys.usageMeters(), "all"],
        queryFn: ({ signal }) =>
          collectPages(
            (cursor, signal) => listUsageMeters(PAGE_MAX, cursor, signal),
            signal
          ),
        staleTime: CATALOG_STALE_MS,
        meta: { errorAction: "Load usage meters" },
      }),
    usageMeter: (key: string) =>
      queryOptions({
        queryKey: queryKeys.usageMeter(key),
        queryFn: ({ signal }) => getUsageMeter(key, signal),
        enabled: Boolean(key),
        meta: { errorAction: "Load usage meter" },
      }),
    // incidents pages the incidents a filter names.
    incidents: (
      filter: IncidentFilter,
      page: { limit: number; cursor?: string }
    ) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "incidents", "list", filter, page],
        queryFn: ({ signal }) =>
          listIncidents(
            filter,
            { limit: page.limit, cursor: page.cursor || undefined },
            signal
          ),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load incidents" },
      }),
    // incident is one incident; its page reports one that is not there.
    incident: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "incidents", id],
        queryFn: ({ signal }) => getIncident(id, signal),
        enabled: Boolean(id),
      }),
    // incidentItems pages the records one incident is about: the open ones,
    // or with all every one.
    incidentItems: (
      id: string,
      page: { limit: number; cursor?: string },
      all = false
    ) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "incidents", id, "items", all, page],
        queryFn: ({ signal }) =>
          listIncidentItems(
            id,
            {
              limit: page.limit,
              cursor: page.cursor || undefined,
              include_cleared: all || undefined,
            },
            signal
          ),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load the incident's items" },
      }),
    pendingActions: (params: PendingActionsQuery = {}) => {
      const normalized = {
        category: params.category ?? null,
        limit: params.limit ?? 25,
        cursor: params.cursor || null,
      }
      return queryOptions({
        queryKey: [...queryKeys.ops(), "pending-actions", normalized],
        queryFn: ({ signal }) =>
          getPendingActions(
            {
              category: params.category,
              limit: normalized.limit,
              cursor: params.cursor || undefined,
            },
            signal
          ),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load pending actions" },
      })
    },
    incidentTriage: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "incidents", "triage"],
        queryFn: ({ signal }) =>
          metricsQuery(
            {
              measures: ["open_incidents"],
              by: ["incident_group", "incident_type", "needs_person", "severity"],
              range: { last: "1d" },
            },
            signal
          ),
        meta: { errorAction: "Load the incident triage counts" },
      }),
    incidentGauges: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "incidents", "gauges"],
        queryFn: async ({ signal }): Promise<IncidentGauges> => {
          const result = await metricsQuery(
            {
              measures: ["open_incidents"],
              by: ["incident_group"],
              range: { last: "1d" },
            },
            signal
          )
          const group: Record<string, number> = {}
          for (const row of result.rows)
            group[String(row[0])] = Number(row[1] ?? 0)
          return {
            total_open: Object.values(group).reduce((n, v) => n + v, 0),
            orphaned_members: group.orphaned ?? 0,
            freeloaders: group.freeloader ?? 0,
            duplicate_coverage: group.duplicate_coverage ?? 0,
          }
        },
        meta: { errorAction: "Load the incident gauges" },
      }),
    merchantConfiguration: (errorAction?: string) =>
      queryOptions({
        queryKey: queryKeys.settings(),
        queryFn: ({ signal }) => getMerchantConfiguration(signal),
        staleTime: CONFIG_STALE_MS,
        meta: queryErrorMeta(errorAction),
      }),
    merchantControls: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "controls"],
        queryFn: ({ signal }) => getMerchantControls(signal),
        staleTime: CONFIG_STALE_MS,
        meta: { errorAction: "Load the merchant's controls" },
      }),
    connections: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "connections"],
        queryFn: ({ signal }) => listConnections(signal),
        refetchInterval: 60_000,
        meta: { errorAction: "Load connections" },
      }),
    psps: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "psps"],
        queryFn: ({ signal }) => listPSPs(signal),
        staleTime: CONFIG_STALE_MS,
        meta: { errorAction: "Load PSPs" },
      }),
    cardVaults: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "card-vaults"],
        queryFn: ({ signal }) => listCardVaults(signal),
        staleTime: CONFIG_STALE_MS,
        meta: { errorAction: "Load card vaults" },
      }),
    cardVaultStats: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "card-vault-stats"],
        queryFn: ({ signal }) => listCardVaultStats(signal),
        refetchInterval: 60_000,
        meta: { errorAction: "Load card vault stats" },
      }),
    rails: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "rails"],
        queryFn: ({ signal }) => listRails(signal),
        staleTime: Infinity,
        meta: { errorAction: "Load rails" },
      }),
    config: () =>
      queryOptions({
        queryKey: ["config"],
        queryFn: ({ signal }) => getConfig(signal),
        staleTime: 5 * 60_000,
        meta: { errorAction: "Load configuration" },
      }),
    access: () =>
      queryOptions({
        queryKey: [...queryKeys.merchant(), "access"],
        queryFn: ({ signal }) => getAdminAccess(signal),
        enabled: client.canAuthenticate,
        staleTime: 5 * 60_000,
        meta: { errorAction: "Load your access" },
      }),
    dashboard: () =>
      queryOptions({
        queryKey: queryKeys.dashboard(),
        queryFn: ({ signal }) => getDashboard(signal),
        staleTime: CONFIG_STALE_MS,
        meta: { errorAction: "Load dashboard" },
      }),
    // The registry changes only with a deployment.
    metricsSchema: (enabled = true) =>
      queryOptions({
        queryKey: [...queryKeys.dashboard(), "schema"],
        queryFn: ({ signal }) => getMetricsSchema(signal),
        staleTime: Infinity,
        enabled,
        meta: { errorAction: "Load the metrics schema" },
      }),
    // A read shown on page, batched with the reads asked beside it: the
    // page's currency applies where its measures take one and it names none.
    widgetMetrics: (query?: QueryMetricsParams, page?: MetricsPage) =>
      queryOptions({
        queryKey: [
          ...queryKeys.dashboard(),
          "metrics",
          query ?? "unselected",
          page ?? null,
        ],
        queryFn: () => metricsBatcher.query(query!, page),
        enabled: Boolean(query),
      }),
    // page as the server settles it: its range, currencies and the PSPs'
    // known-through, read in the batch of the reads shown on it.
    metricsPage: (page: MetricsPage, enabled = true) =>
      queryOptions({
        queryKey: [...queryKeys.dashboard(), "page", page],
        queryFn: () => metricsBatcher.page(page),
        enabled,
      }),
    revenueReport: (month: string) =>
      queryOptions({
        queryKey: [...queryKeys.dashboard(), "revenue-report", month],
        queryFn: ({ signal }) => getRevenueReport(month, signal),
        meta: { errorAction: "Load the revenue report" },
      }),
    disputePrograms: (at?: string) =>
      queryOptions({
        queryKey: [...queryKeys.dashboard(), "dispute-programs", at ?? "now"],
        queryFn: ({ signal }) => listDisputePrograms(at, signal),
        staleTime: CATALOG_STALE_MS,
        meta: { errorAction: "Load dispute programs" },
      }),
    // The bell is the open incidents that need a person, neither
    // acknowledged nor snoozed: a page of them, the gravest first. Nothing
    // polls them: the bell reads them on mount, when it opens, on return to
    // the page and on navigation, and acting on an incident invalidates them.
    notifications: (enabled: boolean) =>
      queryOptions({
        queryKey: queryKeys.notifications(),
        queryFn: ({ signal }) =>
          listIncidents(
            { needs_person: true, acknowledged: false },
            { limit: BELL_PAGE },
            signal
          ),
        enabled,
        staleTime: 60_000,
        retry: false,
      }),
    discounts: (
      filters: DiscountFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [...queryKeys.discounts(), "list", filters, limit, cursor],
        queryFn: ({ signal }) =>
          listDiscounts(filters, { limit, cursor: cursor || undefined }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load discounts" },
      }),
    discount: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.discounts(), id],
        queryFn: ({ signal }) => getDiscount(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load discount" },
      }),
    discountCodes: (
      filters: DiscountCodeFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [
          ...queryKeys.discountCodes(),
          "list",
          filters,
          limit,
          cursor,
        ],
        queryFn: ({ signal }) =>
          listDiscountCodes(
            filters,
            { limit, cursor: cursor || undefined },
            signal
          ),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load promo codes" },
      }),
    customerDiscounts: (
      customerId: string,
      filters: CustomerDiscountFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [
          ...queryKeys.customer(customerId),
          "discounts",
          filters,
          limit,
          cursor,
        ],
        queryFn: ({ signal }) =>
          listCustomerDiscounts(
            customerId,
            filters,
            { limit, cursor: cursor || undefined },
            signal
          ),
        enabled: Boolean(customerId),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load customer discounts" },
      }),
    creditNotes: (
      filters: CreditNoteFilters,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [...queryKeys.creditNotes(), "list", filters, limit, cursor],
        queryFn: ({ signal }) =>
          listCreditNotes(
            filters,
            { limit, cursor: cursor || undefined },
            signal
          ),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load credit notes" },
      }),
    creditNote: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.creditNotes(), id],
        queryFn: ({ signal }) => getCreditNote(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load credit note" },
      }),
    taxProviders: () =>
      queryOptions({
        queryKey: [...queryKeys.taxProviders(), "list"],
        queryFn: ({ signal }) => listTaxProviders(signal),
        meta: { errorAction: "Load tax providers" },
      }),
    duplicateResolutions: (filters: DuplicateResolutionFilters = {}) =>
      queryOptions({
        queryKey: [...queryKeys.duplicateResolutions(), filters],
        queryFn: ({ signal }) => listDuplicateResolutions(filters, signal),
        meta: { errorAction: "Load duplicate resolutions" },
      }),
    duplicateResolution: (id: string) =>
      queryOptions({
        queryKey: [...queryKeys.duplicateResolutions(), id],
        queryFn: ({ signal }) => getDuplicateResolution(id, signal),
        enabled: Boolean(id),
        meta: { errorAction: "Load duplicate resolution" },
      }),
  }
  return { queryKeys, merchantQueryKeys, adminQueries }
}
