import type { AdminClient } from "./api/client"
import type { AdminAPI } from "./api"
import { keepPreviousData, queryOptions } from "@tanstack/react-query"
import { collectCursorPages } from "#orck/admin/lib/api/client"

import type { ListPage, PendingActionFilter } from "#orck/client/generated/wire"
import {
  PAGE_MAX,
  type AttemptFilters,
  type CustomerFilter,
  type CycleFilters,
  type PaymentFilters,
  type ProposalFilter,
  type SubscriptionFilters,
} from "#orck/admin/lib/api/endpoints"
import {
  type MetricsPage,
  type QueryMetricsParams,
} from "#orck/admin/lib/api/metrics"
import { createMetricsBatcher } from "#orck/admin/lib/metrics-batch"

import type { FindingsGauges } from "#orck/admin/lib/api/types"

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
  return { data, next_cursor: null }
}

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
  attempts: () => [...root(), "payment-attempts"] as const,
  cycles: () => [...root(), "renewals"] as const,
  catalog: () => [...root(), "catalog"] as const,
  usageMeters: () => [...root(), "catalog", "meters"] as const,
  usageMeter: (key: string) => [...root(), "catalog", "meters", key] as const,
  settings: () => [...root(), "settings"] as const,
  alerts: () => [...root(), "alerts"] as const,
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
    getCustomer,
    getMerchantConfiguration,
    getMerchantControls,
    getPayment,
    getPaymentAttempt,
    getPrice,
    getPriceHistory,
    getProduct,
    getRenewal,
    getSubscription,
    getDunningPlan,
    getSubscriptionHistory,
    getUsageMeter,
    listCustomerEntitlements,
    listCustomerPaymentMethods,
    listCustomerProductAccess,
    listCustomers,
    listSharedCards,
    listFindings,
    listFindingSubjects,
    getFindingSummary,
    listDestructiveHolds,
    getForecast,
    listPendingActions,
    listProposals,
    listPaymentAttempts,
    listPSPs,
    listCustodians,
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
    listWebhooks,
    getDashboard,
    getMetricsSchema,
    metricsQuery,
    metricsBatch,
    listDisputePrograms,
    getRevenueReport,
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
            { customer_id: id },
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
        meta: queryErrorMeta(options.errorAction),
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
        meta: { errorAction: "Load usage meters" },
      }),
    usageMeter: (key: string) =>
      queryOptions({
        queryKey: queryKeys.usageMeter(key),
        queryFn: ({ signal }) => getUsageMeter(key, signal),
        enabled: Boolean(key),
        meta: { errorAction: "Load usage meter" },
      }),
    // findings pages the open findings of a class, one per cause.
    findings: (
      filters: { class: "issue" | "info"; include_snoozed: boolean },
      page: { limit: number; cursor?: string },
      enabled = true
    ) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "findings", { ...filters, ...page }],
        queryFn: ({ signal }) =>
          listFindings(filters, page.limit, signal, page.cursor || undefined),
        placeholderData: keepPreviousData,
        enabled,
        meta: { errorAction: "Load findings" },
      }),
    // findingSubjects pages the records one finding's cause affects.
    findingSubjects: (id: string, page: { limit: number; cursor?: string }) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "findings", id, "subjects", page],
        queryFn: ({ signal }) =>
          listFindingSubjects(id, page.limit, page.cursor || undefined, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load affected records" },
      }),
    destructiveHolds: (enabled = true) =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "destructive-holds"],
        queryFn: ({ signal }) =>
          collectPages(
            (cursor, signal) => listDestructiveHolds(cursor, signal),
            signal
          ),
        enabled,
        meta: { errorAction: "Load holds" },
      }),
    forecast: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "forecast"],
        queryFn: ({ signal }) => getForecast(signal),
        meta: { errorAction: "Load the forecast" },
      }),
    proposals: (filter: ProposalFilter, limit: number, cursor?: string) =>
      queryOptions({
        queryKey: [
          ...queryKeys.ops(),
          "pending-actions",
          "proposals",
          { filter, limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listProposals(filter, filter.ids ? {} : { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load proposed changes" },
      }),
    pendingActions: (
      filter: PendingActionFilter,
      limit: number,
      cursor?: string
    ) =>
      queryOptions({
        queryKey: [
          ...queryKeys.ops(),
          "pending-actions",
          { filter, limit, cursor },
        ],
        queryFn: ({ signal }) =>
          listPendingActions(filter, { limit, cursor }, signal),
        placeholderData: keepPreviousData,
        meta: { errorAction: "Load pending actions" },
      }),
    findingSummary: () =>
      queryOptions({
        queryKey: [...queryKeys.ops(), "findings", "summary"],
        queryFn: async ({ signal }): Promise<FindingsGauges> => {
          const result = await metricsQuery(
            {
              measures: ["open_findings"],
              by: ["finding_group"],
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
        meta: { errorAction: "Load the findings summary" },
      }),
    merchantConfiguration: (errorAction?: string) =>
      queryOptions({
        queryKey: queryKeys.settings(),
        queryFn: ({ signal }) => getMerchantConfiguration(signal),
        meta: queryErrorMeta(errorAction),
      }),
    merchantControls: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "controls"],
        queryFn: ({ signal }) => getMerchantControls(signal),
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
        meta: { errorAction: "Load PSPs" },
      }),
    custodians: () =>
      queryOptions({
        queryKey: [...queryKeys.settings(), "custodians"],
        queryFn: ({ signal }) => listCustodians(signal),
        meta: { errorAction: "Load card vaults" },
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
        staleTime: 5 * 60_000,
        meta: { errorAction: "Load your access" },
      }),
    webhooks: () =>
      queryOptions({
        queryKey: [...queryKeys.alerts(), "webhooks"],
        queryFn: ({ signal }) => listWebhooks(signal),
        meta: { errorAction: "Load webhooks" },
      }),
    dashboard: () =>
      queryOptions({
        queryKey: queryKeys.dashboard(),
        queryFn: ({ signal }) => getDashboard(signal),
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
        meta: { errorAction: "Load dispute programs" },
      }),
    // The bell lists the open issues that need a person and counts them, one
    // per cause, without acknowledged or snoozed ones. Nothing polls them: the
    // bell reads them when it opens, on return to the page and on navigation,
    // and resolving, acknowledging or snoozing a finding invalidates them.
    notifications: (enabled: boolean) =>
      queryOptions({
        queryKey: queryKeys.notifications(),
        queryFn: ({ signal }) =>
          listFindings({ status: "requires_review" }, 10, signal),
        enabled,
      }),
    unreadNotifications: () =>
      queryOptions({
        queryKey: [...queryKeys.notifications(), "count"],
        queryFn: async ({ signal }) =>
          (await getFindingSummary(signal)).needs_attention,
        retry: false,
      }),
  }
  return { queryKeys, merchantQueryKeys, adminQueries }
}
