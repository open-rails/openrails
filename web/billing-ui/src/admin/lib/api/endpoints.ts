import type { AdminClient } from "./client"
import { type CursorEnvelope, type PageRequest } from "./client"

import type {
  DunningPlan,
  AccessReport,
  AccessReportLine,
  AdminAccess,
  AlertWebhook,
  Allowance,
  Application,
  CatalogApplicationReceipt,
  Connection,
  CreateAlertWebhookParams,
  CreatePSPParams,
  Custodian,
  SetCustodianParams,
  CreatePriceParams,
  Customer,
  CustomerSettingsResult,
  DestructiveHold,
  Finding,
  FindingResolution,
  FindingResults,
  FindingSubject,
  FindingSummary,
  Forecast,
  ListPage,
  MerchantConfigurationState,
  MerchantControls,
  Meter,
  PSP,
  Payment,
  PaymentAttempt,
  PaymentMethod,
  PendingAction,
  PendingActionDecision,
  PendingActionDecisionParams,
  PendingActionFilter,
  Price,
  PriceKeyMovement,
  Product,
  PublicConfig,
  RatePrice,
  Renewal,
  RefundPaymentParams,
  SubscriptionChangeOption,
  SubscriptionHistory,
  UpdateAlertWebhookParams,
  UpdateCustomerParams,
  UpdateMerchantConfigurationParams,
  UpdateMerchantControlsParams,
  UpdatePSPParams,
  UpdatePriceParams,
  UpdateProductParams,
} from "#orck/client/generated/wire"

import type {
  AdminSubscription,
  CustomerEntitlement,
  PSPRoutingPreview,
  RawProductAccessGrant,
  PriceMigration,
  PriceMigrationCancel,
  PriceMigrationPreview,
  ChangeSubscriptionParams,
  SubscriptionChange,
  SubscriptionChangePreview,
} from "./types"

export interface ProductGrant {
  productId: string
  hours?: number
  endsAt?: string
  reason?: "comp" | "staff"
  note?: string
}

// --- Customers ---

// CustomerFilter is a customers list's: search finds by username, email,
// name or id; members keeps the customers holding access now.
export interface CustomerFilter {
  search?: string
  members?: boolean
}

// --- Subscriptions ---

export interface SubscriptionFilters {
  status?: string
  // state is a subscription's state as a merchant reads it (Subscription.state).
  state?: string
  // dunning "true" keeps the subscriptions past_due or awaiting_method.
  dunning?: string
  rail?: string
  customer_id?: string
  price_id?: string
  product_id?: string
  // UTC dates (YYYY-MM-DD).
  expires_before?: string
  canceled_after?: string
  started_after?: string
  started_before?: string
  // created_at (newest first), started_at (latest start first),
  // current_period_ends_at (soonest first) or canceled_at (latest first).
  sort?: string
  // at_risk "true" keeps the subscriptions whose MRR is at risk.
  at_risk?: string
}

// --- Payments ---

// Payments are listed newest first.
export interface PaymentFilters {
  // ids is a comma-separated list of payment ids.
  ids?: string
  customer_id?: string
  subscription_id?: string
  invoice_id?: string
  status?: Payment["status"]
  rail?: string
  kind?: Payment["kind"]
  transaction_id?: string
}

// --- Payment attempts and renewals (#1116) ---
// Filters are the API's query parameters verbatim; a text filter is one value
// or a comma-separated list, so a console URL carries them unchanged.

export type AttemptFilters = Partial<
  Record<(typeof ATTEMPT_FILTERS)[number], string>
>

export const ATTEMPT_FILTERS = [
  "kind",
  "owner",
  "outcome",
  "decline_cause",
  "reason",
  "response_code",
  "card_entry",
  "source",
  "observed_via",
  "avs_result",
  "cvv_result",
  "psp_id",
  "customer_id",
  "payment_id",
  "invoice_id",
  "subscription_id",
  "cycle_id",
  "transaction_id",
  "since",
  "until",
] as const

export type CycleFilters = Partial<
  Record<(typeof CYCLE_FILTERS)[number], string>
>

export const CYCLE_FILTERS = [
  "owner",
  "first_outcome",
  "miss_reason",
  "outcome",
  "psp_id",
  "subscription_id",
  "due_since",
  "due_until",
] as const

// filtersFrom reads the named filters from a console URL.
// AccessReportLineFilter narrows an access report's lines.
export interface AccessReportLineFilter {
  verdict?: AccessReportLine["verdict"]
  psp_id?: string
}

// ProposalFilter narrows the proposals: ids alone names up to 100.
export interface ProposalFilter {
  ids?: string
  kind?: NonNullable<Finding["change"]>["kind"]
  psp_id?: string
}

export function filtersFrom<K extends string>(
  params: URLSearchParams,
  keys: readonly K[]
): Partial<Record<K, string>> {
  const out: Partial<Record<K, string>> = {}
  for (const key of keys) {
    const v = params.get(key)?.trim()
    if (v) out[key] = v
  }
  return out
}

// Rails whose refunds route through a provider API today (admin_payments.go);
// off-rail payments are refunded where they were taken.
export const REFUNDABLE_RAILS = ["nmi", "stripe"]

// --- Catalog ---

// PAGE_MAX is the largest page a list route serves.
export const PAGE_MAX = 500

export interface ProductRequest {
  key: string
  display_name: string
  description: string
  tier_group?: string
  tier_rank?: number
  entitlements?: string[]
}

export interface UsageMeterRequest {
  event_type: string
  value_property: string
  aggregation: "sum" | "count"
  unit?: string
  group_by: Record<string, string>
  // Omitted keeps the meter's rate card; null removes it.
  rate_card?: DefaultUsageRateCardRequest | null
  // The meter's revision this edit read; 0 for a new meter.
  expected_revision?: number
}

export interface DefaultUsageRateCardRequest {
  product_id: string
  filter: Record<string, string[]>
  price: RatePrice
  allowance?: Allowance
}

export type { CatalogApplicationReceipt } from "#orck/client/generated/wire"
export function createEndpoints(client: AdminClient) {
  const { api } = client

  // --- Customers ---

  // listCustomers is a page of customers: those a search finds, members
  // keeping those holding access now.
  const listCustomers = (
    filter: CustomerFilter,
    limit: number,
    cursor: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<Customer>>("/admin/customers", {
      query: {
        search: filter.search,
        members: filter.members || undefined,
        limit,
        cursor,
      },
      signal,
    })

  // getCustomer is one customer: settings, and per currency its balance,
  // arrears and collection card. Its lists are their own routes.
  const getCustomer = (customerId: string, signal?: AbortSignal) =>
    api<Customer>(`/admin/customers/${customerId}`, { signal })

  const listCustomerEntitlements = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<CustomerEntitlement>>("/admin/entitlements", {
      query: { customer_id: customerId, ...page },
      signal,
    })

  const listCustomerProductAccess = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<RawProductAccessGrant>>("/admin/product-access", {
      query: { customer_id: customerId, ...page },
      signal,
    })

  const listCustomerPaymentMethods = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PaymentMethod>>(
      `/admin/customers/${customerId}/payment-methods`,
      { query: { ...page }, signal }
    )

  // grantProductAccess grants one product free; the customer holds its keys
  // while the grant is live.
  const grantProductAccess = (customerId: string, grant: ProductGrant) =>
    api<{ items: RawProductAccessGrant[] }>(`/admin/product-access`, {
      method: "POST",
      headers: { "Idempotency-Key": crypto.randomUUID() },
      body: {
        items: [
          {
            customer_id: customerId,
            product_id: grant.productId,
            ...(grant.hours ? { hours: grant.hours } : {}),
            ...(grant.endsAt ? { ends_at: grant.endsAt } : {}),
            ...(grant.reason ? { reason: grant.reason } : {}),
            ...(grant.note ? { note: grant.note } : {}),
          },
        ],
      },
    })

  // revokeProductAccess takes a product back; the window keeps its row and the
  // reason.
  const revokeProductAccess = (grantId: string, reason: string) =>
    api<void>(`/admin/product-access/${grantId}/revoke`, {
      method: "POST",
      body: { reason },
    })

  const listSubscriptions = (
    filters: SubscriptionFilters,
    limit: number,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<CursorEnvelope<AdminSubscription>>("/admin/subscriptions", {
      query: { ...filters, limit, ...(cursor ? { cursor } : {}) },
      signal,
    })

  const getSubscription = (id: string, signal?: AbortSignal) =>
    api<AdminSubscription>(`/admin/subscriptions/${id}`, { signal })

  const getDunningPlan = (signal?: AbortSignal) =>
    api<DunningPlan>("/admin/subscriptions/dunning-plan", { signal })

  const cancelSubscription = (
    id: string,
    reason: string,
    revokeAccess: boolean,
    stopDunning = false
  ) =>
    api<AdminSubscription>(`/admin/subscriptions/${id}/cancel`, {
      method: "POST",
      body: stopDunning
        ? { reason, revoke_access: true, stop_dunning: true }
        : { reason, revoke_access: revokeAccess },
    })

  const resumeSubscription = (id: string) =>
    api<AdminSubscription>(`/admin/subscriptions/${id}/resume`, {
      method: "POST",
    })

  // null makes the subscription follow the customer's default card.
  const changeSubscriptionPaymentMethod = (
    id: string,
    paymentMethodId: string | null
  ) =>
    api<AdminSubscription>(`/admin/subscriptions/${id}/payment-method`, {
      method: "PUT",
      body: { payment_method_id: paymentMethodId },
    })

  const listSubscriptionChangeOptions = (id: string, signal?: AbortSignal) =>
    api<ListPage<SubscriptionChangeOption>>(
      `/admin/subscriptions/${id}/change/options`,
      { signal }
    )

  const previewSubscriptionChange = (
    id: string,
    change: ChangeSubscriptionParams
  ) =>
    api<SubscriptionChangePreview>(
      `/admin/subscriptions/${id}/change/preview`,
      {
        method: "POST",
        body: change,
      }
    )

  // A change is a durable operation keyed by this header: the same key replays
  // its result, so a retry must reuse the key of the reviewed change.
  const changeSubscription = (
    id: string,
    change: ChangeSubscriptionParams,
    idempotencyKey: string
  ) =>
    api<SubscriptionChange>(`/admin/subscriptions/${id}/change`, {
      method: "POST",
      headers: { "Idempotency-Key": idempotencyKey },
      body: change,
    })

  const listPayments = (
    filters: PaymentFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Payment>>("/admin/payments", {
      query: { ...filters, ...page },
      signal,
    })

  const getPayment = (id: string, signal?: AbortSignal) =>
    api<Payment>(`/admin/payments/${id}`, { signal })

  // refundPayment answers the refund: succeeded, or pending (202) while the
  // rail settles it.
  const refundPayment = (
    id: string,
    amount: string,
    reason: string,
    revokeAccess: boolean
  ) => {
    const body: RefundPaymentParams = {
      amount,
      reason: reason || undefined,
      revoke_access: revokeAccess,
    }
    return api<Payment>(`/admin/payments/${id}/refunds`, {
      method: "POST",
      headers: { "Idempotency-Key": crypto.randomUUID() },
      body,
    })
  }

  const listPaymentAttempts = (
    filters: AttemptFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PaymentAttempt>>("/admin/payment-attempts", {
      query: { ...filters, ...page },
      signal,
    })

  const getPaymentAttempt = (id: string, signal?: AbortSignal) =>
    api<PaymentAttempt>(`/admin/payment-attempts/${id}`, { signal })

  const listRenewals = (
    filters: CycleFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Renewal>>("/admin/renewals", {
      query: { ...filters, ...page },
      signal,
    })

  const getRenewal = (id: string, signal?: AbortSignal) =>
    api<Renewal>(`/admin/renewals/${id}`, { signal })

  // getSubscriptionHistory is a page of what was recorded of a subscription,
  // newest first: its transitions, attempts, changes and operations.
  const getSubscriptionHistory = (
    id: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<SubscriptionHistory>(
      `/admin/subscriptions/${encodeURIComponent(id)}/history`,
      { query: { ...page }, signal }
    )

  // archived: false lists live products, true archived ones, undefined both.
  // Each product carries its current prices.
  const listProducts = (
    limit: number,
    cursor?: string,
    archived?: boolean,
    signal?: AbortSignal
  ) =>
    api<ListPage<Product>>("/catalog/products", {
      query: { limit, cursor, archived },
      signal,
    })

  const getProduct = (id: string, signal?: AbortSignal) =>
    api<Product>(`/catalog/products/${id}`, { signal })

  const createProduct = (body: ProductRequest) =>
    api<Product>("/catalog/products", { method: "POST", body })

  // updateProduct is a merge patch: omitted fields stay, null clears
  // description and tier_group; entitlements: [] clears the granted keys.
  const updateProduct = (id: string, body: UpdateProductParams) =>
    api<Product>(`/catalog/products/${id}`, {
      method: "PATCH",
      body,
    })

  const listUsageMeters = (
    limit = PAGE_MAX,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<Meter>>("/catalog/meters", {
      query: { limit, cursor },
      signal,
    })

  const getUsageMeter = (key: string, signal?: AbortSignal) =>
    api<Meter>(`/catalog/meters/${encodeURIComponent(key)}`, {
      signal,
    })

  const putUsageMeter = (key: string, body: UsageMeterRequest) =>
    api<Meter>(`/catalog/meters/${encodeURIComponent(key)}`, {
      method: "PUT",
      body,
    })

  // putUsageMeterRateCard sets a meter's rate card, or removes it with null.
  // The rate card is a field of the meter, so the meter is restated with it.
  const putUsageMeterRateCard = (
    meter: Meter,
    rateCard: DefaultUsageRateCardRequest | null
  ) =>
    putUsageMeter(meter.key, {
      event_type: meter.event_type,
      value_property: meter.value_property,
      aggregation: meter.aggregation as UsageMeterRequest["aggregation"],
      unit: meter.unit,
      group_by: meter.group_by ?? {},
      rate_card: rateCard,
      expected_revision: meter.revision,
    })

  const listPrices = (
    limit: number,
    cursor?: string,
    productId?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<Price>>("/catalog/prices", {
      query: { limit, cursor, product_id: productId },
      signal,
    })

  // A price that declares the key of a live price with other terms becomes
  // its new version and archives the old one.
  const createPrice = (body: CreatePriceParams) =>
    api<Price>("/catalog/prices", { method: "POST", body })

  // getPrice returns the price with its state on each linked PSP. verify
  // reads its verification instead, which also reads the provider's copy and
  // reports its drift: a read, never a write, and slow enough that it stays
  // opt-in.
  const getPrice = (id: string, verify = false, signal?: AbortSignal) =>
    api<Price>(
      `/catalog/prices/${encodeURIComponent(id)}${verify ? "/verification" : ""}`,
      { signal }
    )

  // updatePrice archives or restores a price, or changes its PSP links
  // (a PSP set to null is unlinked).
  const updatePrice = (id: string, body: UpdatePriceParams) =>
    api<Price>(`/catalog/prices/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  // getPriceHistory returns the history of a price's key, most recent first:
  // when the key moved to which price.
  const getPriceHistory = (priceId: string, signal?: AbortSignal) =>
    api<ListPage<PriceKeyMovement>>(
      `/catalog/prices/${encodeURIComponent(priceId)}/history`,
      {
        query: { limit: PAGE_MAX },
        signal,
      }
    )

  // --- Price migrations ---

  // previewPriceMigration is the wizard's affected-count dry run, called
  // before the price edit lands: by key with no target it counts every
  // version's subscribers. It never writes. Sent no effective_at, it
  // answers the server's now as effective_at: the wizard's clock.
  const previewPriceMigration = (productKey: string, priceKey: string) =>
    api<PriceMigrationPreview>("/catalog/price-migrations/preview", {
      method: "POST",
      body: { product_key: productKey, price_key: priceKey },
    })

  // createPriceMigration moves the subscribers of every version of priceKey
  // but toPriceId to it, each at its first renewal on or after effectiveAt.
  const createPriceMigration = (
    productKey: string,
    priceKey: string,
    toPriceId: string,
    effectiveAt: string
  ) =>
    api<PriceMigration>("/catalog/price-migrations", {
      method: "POST",
      body: {
        product_key: productKey,
        price_key: priceKey,
        to_price_id: toPriceId,
        effective_at: effectiveAt,
      },
    })

  // listPriceMigrations lists a price key's migrations, newest first.
  const listPriceMigrations = (
    productKey: string,
    priceKey: string,
    limit = 20,
    signal?: AbortSignal
  ) =>
    api<CursorEnvelope<PriceMigration>>("/catalog/price-migrations", {
      query: { product_key: productKey, price_key: priceKey, limit },
      signal,
    })

  const cancelPriceMigration = (id: string) =>
    api<PriceMigrationCancel>(`/catalog/price-migrations/${id}/cancel`, {
      method: "POST",
    })

  // JSON is valid YAML too. Keep the reviewed document byte-for-byte unchanged
  // instead of parsing/re-encoding money in the browser. The server deduplicates
  // batches by their canonical content. force overwrites what edits set.
  const applyCatalog = (document: string, force = false) =>
    api<CatalogApplicationReceipt>("/catalog/apply", {
      method: "POST",
      rawBody: document,
      headers: { "Content-Type": "application/yaml" },
      ...(force ? { query: { force: "true" } } : {}),
    })

  // getCatalogDocument reads the catalog as the document applyCatalog
  // takes: applying it changes nothing.
  const getCatalogDocument = (signal?: AbortSignal) =>
    api<Application>("/catalog/document", { signal })

  // --- Ops ---

  // listFindings reads the findings queue, one finding per cause: the open
  // issues unless a class, type or status is named; type is one finding type
  // or a prefix ending in ".*" (pull.*).
  const listFindings = (
    filters: {
      status?: string
      severity?: string
      type?: string
      class?: "issue" | "info" | "proposal"
      include_snoozed?: boolean
    },
    limit: number,
    signal?: AbortSignal,
    cursor?: string
  ) =>
    api<ListPage<Finding>>("/merchant/findings", {
      query: { ...filters, limit, cursor },
      signal,
    })

  const getFinding = (id: string) => api<Finding>(`/merchant/findings/${id}`)

  // listFindingSubjects pages the records a finding's cause affects.
  const listFindingSubjects = (
    id: string,
    limit: number,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<FindingSubject>>(`/merchant/findings/${id}/subjects`, {
      query: { limit, cursor },
      signal,
    })

  // getFindingSummary is what the bell counts.
  const getFindingSummary = (signal?: AbortSignal) =>
    api<FindingSummary>("/merchant/findings/summary", { signal })

  const acknowledgeFindings = (ids: string[]) =>
    api<FindingResults>("/merchant/findings/acknowledge", {
      method: "POST",
      body: { ids },
    })

  // snoozeFindings hides findings until until; null wakes them.
  const snoozeFindings = (ids: string[], until: string | null) =>
    api<FindingResults>("/merchant/findings/snooze", {
      method: "POST",
      body: { ids, until },
    })

  const resolveFinding = (
    id: string,
    outcome: "approve" | "resolve",
    notes: string,
    subjectKey?: string
  ) =>
    api<FindingResolution>(`/merchant/findings/${id}/resolve`, {
      method: "POST",
      body: { outcome, notes, ...(subjectKey ? { subject_key: subjectKey } : {}) },
    })

  // listDestructiveHolds reads the holds the destructive-action limit opened.
  const listDestructiveHolds = (cursor?: string, signal?: AbortSignal) =>
    api<ListPage<DestructiveHold>>("/merchant/destructive-holds", {
      query: { limit: 100, cursor },
      signal,
    })

  // clearDestructiveHold lifts a hold. The server requires a different person
  // from the one the hold stopped, holding the unlock permission.
  const clearDestructiveHold = (id: string, reason: string) =>
    api<DestructiveHold>(
      `/merchant/destructive-holds/${encodeURIComponent(id)}/clear`,
      { method: "POST", body: { reason } }
    )

  // --- Forecast and pending actions ---

  // getForecast is what the merchant's controls hold now, computed as if they
  // were open; it writes nothing.
  const getForecast = (signal?: AbortSignal) =>
    api<Forecast>("/merchant/forecast", { signal })

  const listPendingActions = (
    filter: PendingActionFilter,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PendingAction>>("/merchant/pending-actions", {
      query: { ...filter, approved: filter.approved ?? undefined, ...page },
      signal,
    })

  // decidePendingActions approves or denies the ids, or a filter's set with
  // the count it expects (409 expected_count_mismatch otherwise). A person
  // only; a dry run decides nothing.
  const decidePendingActions = (
    decision: "approve" | "deny",
    body: PendingActionDecisionParams
  ) =>
    api<PendingActionDecision>(`/merchant/pending-actions/${decision}`, {
      method: "POST",
      body,
    })

  // --- Access report ---

  // startAccessReport replaces the merchant's access report with a new one,
  // read in the background. It changes nothing: its ends and access changes
  // are proposals the pending actions approve.
  const startAccessReport = () =>
    api<AccessReport>("/merchant/access-report", { method: "POST" })

  const getAccessReport = (signal?: AbortSignal) =>
    api<AccessReport>("/merchant/access-report", { signal })

  const listAccessReportLines = (
    filter: AccessReportLineFilter,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<AccessReportLine>>("/merchant/access-report/lines", {
      query: { ...filter, ...page },
      signal,
    })

  // listProposals pages the changes OpenRails will not make without a
  // person: open ones, most severe first, then oldest.
  const listProposals = (
    filter: ProposalFilter,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Finding>>("/merchant/pending-actions/proposals", {
      query: { ...filter, ...page },
      signal,
    })

  // --- Settings ---

  const getMerchantConfiguration = (signal?: AbortSignal) =>
    api<MerchantConfigurationState>("/merchant/configuration", { signal })

  // Merges the fields it names. expected_revision is the revision the form
  // read; a configuration changed since is refused with revision_mismatch.
  const updateMerchantConfiguration = (
    body: UpdateMerchantConfigurationParams
  ) =>
    api<MerchantConfigurationState>("/merchant/configuration", {
      method: "PATCH",
      body,
    })

  // The operator controls: provider writes, the rebill brake and
  // destructive arming. A change needs a person and a reason.
  const getMerchantControls = (signal?: AbortSignal) =>
    api<MerchantControls>("/merchant/controls", { signal })

  const updateMerchantControls = (body: UpdateMerchantControlsParams) =>
    api<MerchantControls>("/merchant/controls", { method: "PATCH", body })

  // Each PSP still carrying work and its link to its provider.
  const listConnections = (signal?: AbortSignal) =>
    api<ListPage<Connection>>("/merchant/connections", { signal })

  // A merchant has a handful of PSPs: one page holds them all.
  const listPSPs = (signal?: AbortSignal) =>
    api<ListPage<PSP>>("/merchant/psps?limit=500", { signal })

  const listCustodians = (signal?: AbortSignal) =>
    api<{ data: Custodian[] }>("/merchant/custodians", { signal })

  const deleteCustomerPaymentMethod = (customer: string, method: string) =>
    api<void>(
      `/admin/customers/${encodeURIComponent(customer)}/payment-methods/${encodeURIComponent(method)}`,
      { method: "DELETE" }
    )

  const putCustodian = (key: string, body: SetCustodianParams) =>
    api<Custodian>(`/merchant/custodians/${encodeURIComponent(key)}`, {
      method: "PUT",
      body,
    })

  // The rail registry is static per build: it arrives with the configuration.
  const listRails = async (signal?: AbortSignal) =>
    (await getConfig(signal)).rails

  // Credentials are write-only and checked with the provider before anything
  // is stored.
  const createPSP = (body: CreatePSPParams) =>
    api<PSP>("/merchant/psps", { method: "POST", body })

  // Changes settings, rotates credentials (omitted ones keep their values) or
  // archives the PSP: the rail's last active PSP needs allow_last
  // (409 psp_last_active). expected_revision refuses a PSP changed since.
  const updatePSP = (id: string, body: UpdatePSPParams) =>
    api<PSP>(`/merchant/psps/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  // previewPSPRouting (or#288) explains which PSP a purchase for this price
  // would use and why each other PSP was passed over. Read-only: it runs the
  // production decision path without creating a session.
  const previewPSPRouting = (
    body: { price_id: string; country?: string; psp?: string },
    signal?: AbortSignal
  ) =>
    api<PSPRoutingPreview>("/merchant/psps/routing-preview", {
      method: "POST",
      body,
      signal,
    })

  // The public configuration: what the deployment serves, the currency
  // registry and the payment setup.
  const getConfig = (signal?: AbortSignal) =>
    api<PublicConfig>("/config", { signal })

  // getAdminAccess is what the signed-in staff member may use of each staff
  // route group that is mounted: the console's areas.
  const getAdminAccess = (signal?: AbortSignal) =>
    api<AdminAccess>("/admin/access", { signal })

  // updateCustomer returns the customer's ID and saved settings.
  const updateCustomer = (customerId: string, params: UpdateCustomerParams) =>
    api<CustomerSettingsResult>(`/admin/customers/${customerId}`, {
      method: "PATCH",
      body: params,
    })

  // --- Alerting: webhooks (#736) ---

  const listWebhooks = (signal?: AbortSignal) =>
    api<ListPage<AlertWebhook>>("/merchant/alert-webhooks", { signal })

  const createWebhook = (body: CreateAlertWebhookParams) =>
    api<AlertWebhook>("/merchant/alert-webhooks", { method: "POST", body })

  // Omitted fields keep their values; the URL is write-only.
  const updateWebhook = (id: string, body: UpdateAlertWebhookParams) =>
    api<AlertWebhook>(`/merchant/alert-webhooks/${id}`, {
      method: "PATCH",
      body,
    })

  const deleteWebhook = (id: string) =>
    api<void>(`/merchant/alert-webhooks/${id}`, { method: "DELETE" })
  return {
    listCustomers,
    getCustomer,
    listCustomerEntitlements,
    listCustomerProductAccess,
    listCustomerPaymentMethods,
    grantProductAccess,
    revokeProductAccess,
    listSubscriptions,
    getSubscription,
    getDunningPlan,
    cancelSubscription,
    resumeSubscription,
    changeSubscriptionPaymentMethod,
    listSubscriptionChangeOptions,
    previewSubscriptionChange,
    changeSubscription,
    listPayments,
    getPayment,
    refundPayment,
    listPaymentAttempts,
    getPaymentAttempt,
    listRenewals,
    getRenewal,
    listProducts,
    getProduct,
    createProduct,
    updateProduct,
    listUsageMeters,
    getUsageMeter,
    putUsageMeter,
    putUsageMeterRateCard,
    listPrices,
    createPrice,
    getPrice,
    updatePrice,
    getPriceHistory,
    getSubscriptionHistory,
    previewPriceMigration,
    createPriceMigration,
    listPriceMigrations,
    cancelPriceMigration,
    applyCatalog,
    getCatalogDocument,
    listFindings,
    getFinding,
    listFindingSubjects,
    getFindingSummary,
    acknowledgeFindings,
    snoozeFindings,
    resolveFinding,
    listDestructiveHolds,
    clearDestructiveHold,
    getForecast,
    listPendingActions,
    decidePendingActions,
    startAccessReport,
    getAccessReport,
    listAccessReportLines,
    listProposals,
    getMerchantConfiguration,
    updateMerchantConfiguration,
    getMerchantControls,
    updateMerchantControls,
    listPSPs,
    listConnections,
    listRails,
    createPSP,
    listCustodians,
    putCustodian,
    deleteCustomerPaymentMethod,
    updatePSP,
    previewPSPRouting,
    getConfig,
    getAdminAccess,
    updateCustomer,
    listWebhooks,
    createWebhook,
    updateWebhook,
    deleteWebhook,
  }
}
