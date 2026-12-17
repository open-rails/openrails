import type { AdminClient, PageRequest } from "./client"

import type {
  DunningPlan,
  ExpiringCardsResponse,
  AdminAccess,
  Application,
  Connection,
  ApprovePendingActionsParams,
  ApprovePendingActionsResult,
  CreatePSPParams,
  CardVault,
  CardVaultStats,
  SetCardVaultParams,
  CreatePriceParams,
  Customer,
  CustomerSettingsResult,
  DeleteResult,
  DiscardPendingActionsParams,
  DiscardPendingActionsResult,
  DismissIncidentParams,
  Dispute,
  Incident,
  IncidentActionParams,
  IncidentActionResult,
  IncidentItem,
  ListPage,
  LogEntry,
  MerchantConfigurationState,
  PricingUnit,
  MerchantControls,
  Meter,
  PSP,
  Payment,
  PaymentAttempt,
  PaymentMethod,
  PendingActionItem,
  PendingActions,
  Price,
  PriceKeyMovement,
  Product,
  PublicConfig,
  Renewal,
  RefundPaymentParams,
  ResolveIncidentParams,
  SharedCard,
  SubscriptionChangeOption,
  SubscriptionHistory,
  UpdateCustomerParams,
  UpdateMerchantConfigurationParams,
  UpdateMerchantControlsParams,
  UpdatePSPParams,
  UpdatePriceParams,
  UpdateProductParams,
} from "#orck/wire"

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
  SubscriptionExplanation,
} from "./types"

export interface ProductGrant {
  productId: string
  hours?: number
  endsAt?: string
  reason?: "comp" | "staff"
  note?: string
}

// IncidentFilter narrows the incidents: the open ones unless state names
// another; a snoozed one only with include_snoozed; needs_person the open
// ones that need a person, acknowledged those a person did or did not
// acknowledge; scope deployment the deployment's own (root's alone).
export interface IncidentFilter {
  scope?: "deployment"
  status?: Incident["status"]
  severity?: string
  type?: string
  needs_person?: boolean
  acknowledged?: boolean
  include_snoozed?: boolean
}

export interface PendingActionsQuery {
  category?: PendingActionItem["category"]
  limit?: number
  cursor?: string
}

// --- Customers ---

// CustomerFilter is a customers list's: search finds by username, email,
// name or id; members keeps the customers holding access now.
export interface CustomerFilter {
  search?: string
  members?: boolean
}

export type ExpiringCardWindowFilter =
  | "expired"
  | "this_month"
  | "next_60_days"
  | "expiring_soon"

// --- Subscriptions ---

export interface SubscriptionFilters {
  status?: string
  dunning_state?: string
  end_reason?: string
  // cancel_at_period_end "true" or "false" filters period-end cancellations.
  cancel_at_period_end?: string
  // dunning "true" keeps subscriptions in dunning (past_due).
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
  // view "renewing_soon" or "awaiting_method" is a staff view the server
  // filters before paging.
  view?: string
}

// --- Payments ---

// Payments are listed newest first.
export interface PaymentFilters {
  // ids reads the payments of these ids, comma-separated, and takes no other
  // filter or page.
  ids?: string
  customer_id?: string
  subscription_id?: string
  invoice_id?: string
  status?: Payment["status"]
  rail?: string
  kind?: Payment["kind"]
  transaction_id?: string
}

export interface DisputeFilters {
  kind?: string
  status?: string
  reason?: string
  network?: string
  psp_id?: string
  customer_id?: string
  payment_id?: string
  from?: string
  to?: string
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
  "renewal_due_at",
  "transaction_id",
  "from",
  "to",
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
  "due_from",
  "due_to",
] as const

// filtersFrom reads the named filters from a console URL.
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
  dimensions: Record<string, string>
  // The meter's revision this edit read; 0 for a new meter.
  expected_revision?: number
}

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
    api<ListPage<Customer>>("/customers", {
      query: {
        search: filter.search,
        members: filter.members || undefined,
        limit,
        cursor,
      },
      signal,
    })

  // listSharedCards pages the cards two or more subscribed customers hold,
  // newest shared subscription first; customer_id keeps one customer's.
  const listSharedCards = (
    filter: { customer_id?: string },
    limit: number,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<SharedCard>>("/shared-cards", {
      query: { ...filter, limit, cursor },
      signal,
    })

  // listExpiringCards pages active and past_due subscriptions whose saved card
  // is already expired or expires within 60 days, alongside summary totals.
  const listExpiringCards = (
    filter: { window?: ExpiringCardWindowFilter },
    limit: number,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ExpiringCardsResponse>("/customers/expiring-cards", {
      query: {
        ...(filter.window ? { window: filter.window } : {}),
        limit,
        ...(cursor ? { cursor } : {}),
      },
      signal,
    })

  // getCustomer is one customer: settings, and per currency its balance,
  // arrears and collection card. Its lists are their own routes.
  const getCustomer = (customerId: string, signal?: AbortSignal) =>
    api<Customer>(`/customers/${customerId}`, { signal })

  const listCustomerEntitlements = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<CustomerEntitlement>>("/entitlements", {
      query: { customer_id: customerId, ...page },
      signal,
    })

  const listCustomerProductAccess = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<RawProductAccessGrant>>("/entitlement-grants", {
      query: { customer_id: customerId, ...page },
      signal,
    })

  // listCustomerChanges pages who changed the customer's own terms, limits
  // and usage suspension, and why, newest first.
  const listCustomerChanges = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<LogEntry>>(`/customers/${customerId}/changes`, {
      query: { ...page },
      signal,
    })

  const listCustomerPaymentMethods = (
    customerId: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PaymentMethod>>(`/customers/${customerId}/payment-methods`, {
      query: { ...page },
      signal,
    })

  // grantProductAccess grants one product free; the customer holds its keys
  // while the grant is live. A retry with the same key replays the same grant.
  const grantProductAccess = (
    customerId: string,
    grant: ProductGrant,
    idempotencyKey: string
  ) =>
    api<RawProductAccessGrant>(`/entitlement-grants`, {
      method: "POST",
      headers: { "Idempotency-Key": idempotencyKey },
      body: {
        customer_id: customerId,
        product_id: grant.productId,
        ...(grant.hours ? { hours: grant.hours } : {}),
        ...(grant.endsAt ? { ends_at: grant.endsAt } : {}),
        ...(grant.reason ? { reason: grant.reason } : {}),
        ...(grant.note ? { note: grant.note } : {}),
      },
    })

  // revokeProductAccess takes a product back; the window keeps its row and the
  // reason.
  const revokeProductAccess = (grantId: string, reason: string) =>
    api<void>(`/entitlement-grants/${grantId}/revoke`, {
      method: "POST",
      body: { reason },
    })

  const listSubscriptions = (
    filters: SubscriptionFilters,
    limit: number,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<AdminSubscription>>("/subscriptions", {
      query: { ...filters, limit, ...(cursor ? { cursor } : {}) },
      signal,
    })

  const getSubscription = (id: string, signal?: AbortSignal) =>
    api<AdminSubscription>(`/subscriptions/${id}`, { signal })

  const getDunningPlan = (signal?: AbortSignal) =>
    api<DunningPlan>("/subscriptions/dunning-plan", { signal })

  const cancelSubscription = (
    id: string,
    reason: string,
    revokeAccess: boolean,
    stopDunning = false
  ) =>
    api<AdminSubscription>(`/subscriptions/${id}/cancel`, {
      method: "POST",
      body: stopDunning
        ? { reason, revoke_access: true, stop_dunning: true }
        : { reason, revoke_access: revokeAccess },
    })

  const resumeSubscription = (id: string) =>
    api<AdminSubscription>(`/subscriptions/${id}/resume`, {
      method: "POST",
    })

  // null makes the subscription follow the customer's default card.
  const changeSubscriptionPaymentMethod = (
    id: string,
    paymentMethodId: string | null
  ) =>
    api<AdminSubscription>(`/subscriptions/${id}/payment-method`, {
      method: "PUT",
      body: { payment_method_id: paymentMethodId },
    })

  const listSubscriptionChangeOptions = (id: string, signal?: AbortSignal) =>
    api<ListPage<SubscriptionChangeOption>>(
      `/subscriptions/${id}/change/options`,
      { signal }
    )

  const previewSubscriptionChange = (
    id: string,
    change: ChangeSubscriptionParams
  ) =>
    api<SubscriptionChangePreview>(`/subscriptions/${id}/change/preview`, {
      method: "POST",
      body: change,
    })

  // A change is a durable operation keyed by this header: the same key replays
  // its result, so a retry must reuse the key of the reviewed change.
  const changeSubscription = (
    id: string,
    change: ChangeSubscriptionParams,
    idempotencyKey: string
  ) =>
    api<SubscriptionChange>(`/subscriptions/${id}/change`, {
      method: "POST",
      headers: { "Idempotency-Key": idempotencyKey },
      body: change,
    })

  const listPayments = (
    filters: PaymentFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Payment>>("/payments", {
      query: { ...filters, ...page },
      signal,
    })

  const getPayment = (id: string, signal?: AbortSignal) =>
    api<Payment>(`/payments/${id}`, { signal })

  const listDisputes = (
    filters: DisputeFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Dispute>>("/disputes", {
      query: { ...filters, ...page },
      signal,
    })

  const getDispute = (id: string, signal?: AbortSignal) =>
    api<Dispute>(`/disputes/${id}`, { signal })

  // refundPayment answers the refund: succeeded, or pending (202) while the
  // rail settles it. A retry with the same key returns the same refund.
  const refundPayment = (
    id: string,
    amount: string,
    reason: string,
    keepAccess: boolean,
    idempotencyKey: string
  ) => {
    const body: RefundPaymentParams = {
      amount,
      reason: reason || undefined,
      keep_access: keepAccess,
    }
    return api<Payment>(`/payments/${id}/refunds`, {
      method: "POST",
      headers: { "Idempotency-Key": idempotencyKey },
      body,
    })
  }

  const listPaymentAttempts = (
    filters: AttemptFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<PaymentAttempt>>("/payment-attempts", {
      query: { ...filters, ...page },
      signal,
    })

  const getPaymentAttempt = (id: string, signal?: AbortSignal) =>
    api<PaymentAttempt>(`/payment-attempts/${id}`, { signal })

  const listRenewals = (
    filters: CycleFilters,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Renewal>>("/renewals", {
      query: { ...filters, ...page },
      signal,
    })

  const getRenewal = (id: string, signal?: AbortSignal) =>
    api<Renewal>(`/renewals/${id}`, { signal })

  // getSubscriptionHistory is a page of what was recorded of a subscription,
  // newest first: its transitions, attempts, changes and operations.
  const getSubscriptionHistory = (
    id: string,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<SubscriptionHistory>(
      `/subscriptions/${encodeURIComponent(id)}/history`,
      { query: { ...page }, signal }
    )

  // getSubscriptionExplain derives a subscription's state read-only from its
  // primary facts and returns its causal proof tree and parity check.
  const getSubscriptionExplain = (id: string, signal?: AbortSignal) =>
    api<SubscriptionExplanation>(
      `/subscriptions/${encodeURIComponent(id)}/explain`,
      { signal }
    )

  // archived: false lists live products, true archived ones, undefined both.
  // Each product carries its current prices.
  const listProducts = (
    limit: number,
    cursor?: string,
    archived?: boolean,
    signal?: AbortSignal
  ) =>
    api<ListPage<Product>>("/products", {
      query: { limit, cursor, archived },
      signal,
    })

  const getProduct = (id: string, signal?: AbortSignal) =>
    api<Product>(`/products/${id}`, { signal })

  const createProduct = (body: ProductRequest) =>
    api<Product>("/products", { method: "POST", body })

  // updateProduct is a merge patch: omitted fields stay, null clears
  // description and tier_group; entitlements: [] clears the granted keys.
  const updateProduct = (id: string, body: UpdateProductParams) =>
    api<Product>(`/products/${id}`, {
      method: "PATCH",
      body,
    })

  const listUsageMeters = (
    limit = PAGE_MAX,
    cursor?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<Meter>>("/meters", {
      query: { limit, cursor },
      signal,
    })

  const getUsageMeter = (key: string, signal?: AbortSignal) =>
    api<Meter>(`/meters/${encodeURIComponent(key)}`, {
      signal,
    })

  const putUsageMeter = (key: string, body: UsageMeterRequest) =>
    api<Meter>(`/meters/${encodeURIComponent(key)}`, {
      method: "PUT",
      body,
    })

  const listPrices = (
    limit: number,
    cursor?: string,
    productId?: string,
    signal?: AbortSignal
  ) =>
    api<ListPage<Price>>("/prices", {
      query: { limit, cursor, product_id: productId },
      signal,
    })

  // A price that declares the key of a live price with other terms becomes
  // its new version and archives the old one.
  const createPrice = (body: CreatePriceParams) =>
    api<Price>("/prices", { method: "POST", body })

  // getPrice returns the price with its state on each linked PSP. verify
  // reads its verification instead, which also reads the provider's copy and
  // reports its drift: a read, never a write, and slow enough that it stays
  // opt-in.
  const getPrice = (id: string, verify = false, signal?: AbortSignal) =>
    api<Price>(
      `/prices/${encodeURIComponent(id)}${verify ? "/verification" : ""}`,
      { signal }
    )

  // updatePrice archives or restores a price, or changes its PSP links
  // (a PSP set to null is unlinked).
  const updatePrice = (id: string, body: UpdatePriceParams) =>
    api<Price>(`/prices/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  // getPriceHistory returns the history of a price's key, most recent first:
  // when the key moved to which price.
  const getPriceHistory = (priceId: string, signal?: AbortSignal) =>
    api<ListPage<PriceKeyMovement>>(
      `/prices/${encodeURIComponent(priceId)}/history`,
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
    api<PriceMigrationPreview>("/price-migrations/preview", {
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
    api<PriceMigration>("/price-migrations", {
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
    api<ListPage<PriceMigration>>("/price-migrations", {
      query: { product_key: productKey, price_key: priceKey, limit },
      signal,
    })

  const cancelPriceMigration = (id: string) =>
    api<PriceMigrationCancel>(`/price-migrations/${id}/cancel`, {
      method: "POST",
    })

  // getCatalogDocument reads the catalog as the document a catalog apply
  // takes: applying it changes nothing.
  const getCatalogDocument = (signal?: AbortSignal) =>
    api<Application>("/catalog/document", { signal })

  // listUnits reads the merchant's own units: catalog staff price in them
  // without reading its configuration.
  const listUnits = (signal?: AbortSignal) =>
    api<ListPage<PricingUnit>>("/pricing-units", { signal })

  // --- Ops ---

  // listIncidents pages the incidents, most severe first, then oldest.
  const listIncidents = (
    filter: IncidentFilter,
    page: PageRequest,
    signal?: AbortSignal
  ) =>
    api<ListPage<Incident>>("/incidents", {
      query: { ...filter, ...page },
      signal,
    })

  // getIncident reads one incident: the merchant's, or with root the
  // deployment's.
  const getIncident = (id: string, signal?: AbortSignal) =>
    api<Incident>(`/incidents/${encodeURIComponent(id)}`, { signal })

  // listIncidentItems pages the records an incident is about: the open ones,
  // or every one with includeCleared.
  const listIncidentItems = (
    id: string,
    page: PageRequest & { include_cleared?: boolean },
    signal?: AbortSignal
  ) =>
    api<ListPage<IncidentItem>>(`/incidents/${encodeURIComponent(id)}/items`, {
      query: { ...page },
      signal,
    })

  const acknowledgeIncident = (id: string) =>
    api<Incident>(`/incidents/${encodeURIComponent(id)}/acknowledge`, {
      method: "POST",
    })

  // snoozeIncident hides an incident until until; null wakes it.
  const snoozeIncident = (id: string, until: string | null) =>
    api<Incident>(`/incidents/${encodeURIComponent(id)}/snooze`, {
      method: "POST",
      body: { until },
    })

  // dismissIncident accepts an incident with why, or dismisses one item of
  // it, never raised again.
  const dismissIncident = (id: string, body: DismissIncidentParams) =>
    api<Incident>(`/incidents/${encodeURIComponent(id)}/dismiss`, {
      method: "POST",
      body,
    })

  const resolveIncident = (id: string, body: ResolveIncidentParams) =>
    api<Incident>(`/incidents/${encodeURIComponent(id)}/resolve`, {
      method: "POST",
      body,
    })

  // actOnIncident approves one of the incident's actions, saying why: it
  // re-checks the facts it acts on first (incident_facts_moved when they
  // moved). A person only.
  const actOnIncident = (
    id: string,
    action: string,
    body: IncidentActionParams
  ) =>
    api<IncidentActionResult>(
      `/incidents/${encodeURIComponent(id)}/actions/${encodeURIComponent(action)}`,
      { method: "POST", body }
    )

  // --- Pending actions ---

  const getPendingActions = (
    params: PendingActionsQuery = {},
    signal?: AbortSignal
  ) =>
    api<PendingActions>("/pending-actions", {
      query: {
        category: params.category,
        limit: params.limit,
        cursor: params.cursor || undefined,
      },
      signal,
    })

  const approvePendingActions = (body: ApprovePendingActionsParams) =>
    api<ApprovePendingActionsResult>("/pending-actions/approve", {
      method: "POST",
      body,
    })

  const discardPendingActions = (body: DiscardPendingActionsParams) =>
    api<DiscardPendingActionsResult>("/pending-actions/discard", {
      method: "POST",
      body,
    })

  // --- Settings ---

  const getMerchantConfiguration = (signal?: AbortSignal) =>
    api<MerchantConfigurationState>("/configuration", { signal })

  // Merges the fields it names. expected_revision is the revision the form
  // read; a configuration changed since is refused with revision_mismatch.
  const updateMerchantConfiguration = (
    body: UpdateMerchantConfigurationParams
  ) =>
    api<MerchantConfigurationState>("/configuration", {
      method: "PATCH",
      body,
    })

  // The operator controls: provider writes, the rebill brake and
  // destructive arming. A change needs a person and a reason.
  const getMerchantControls = (signal?: AbortSignal) =>
    api<MerchantControls>("/controls", { signal })

  const updateMerchantControls = (body: UpdateMerchantControlsParams) =>
    api<MerchantControls>("/controls", { method: "PATCH", body })

  // Each PSP still carrying work and its link to its provider.
  const listConnections = (signal?: AbortSignal) =>
    api<ListPage<Connection>>("/connections", { signal })

  // A merchant has a handful of PSPs: one page holds them all.
  const listPSPs = (signal?: AbortSignal) =>
    api<ListPage<PSP>>("/psps?limit=500", { signal })

  const listCardVaults = (signal?: AbortSignal) =>
    api<{ data: CardVault[] }>("/card-vaults", { signal })

  const listCardVaultStats = (signal?: AbortSignal) =>
    api<{ data: CardVaultStats[] }>("/card-vaults/stats", { signal })

  const deleteCustomerPaymentMethod = (customer: string, method: string) =>
    api<void>(
      `/customers/${encodeURIComponent(customer)}/payment-methods/${encodeURIComponent(method)}`,
      { method: "DELETE" }
    )

  const putCardVault = (key: string, body: SetCardVaultParams) =>
    api<CardVault>(`/card-vaults/${encodeURIComponent(key)}`, {
      method: "PUT",
      body,
    })

  // The rail registry is static per build: it arrives with the configuration.
  const listRails = async (signal?: AbortSignal) =>
    (await getConfig(signal)).rails

  // Credentials are write-only and checked with the provider before anything
  // is stored.
  const createPSP = (body: CreatePSPParams) =>
    api<PSP>("/psps", { method: "POST", body })

  // Changes settings, rotates credentials (omitted ones keep their values) or
  // archives the PSP: the rail's last active PSP needs allow_last
  // (409 psp_last_active). expected_revision refuses a PSP changed since.
  const updatePSP = (id: string, body: UpdatePSPParams) =>
    api<PSP>(`/psps/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body,
    })

  // Permanently deletes a PSP with no tied subscriptions, payments, or other
  // billing history, removing both its Vault document and database row.
  const deletePSP = (id: string) =>
    api<DeleteResult>(`/psps/${encodeURIComponent(id)}`, {
      method: "DELETE",
    })

  // previewPSPRouting (or#288) explains which PSP a purchase for this price
  // would use and why each other PSP was passed over. Read-only: it runs the
  // production decision path without creating a session.
  const previewPSPRouting = (
    body: { price_id: string; psp?: string },
    signal?: AbortSignal
  ) =>
    api<PSPRoutingPreview>("/psps/routing-preview", {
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
    api<AdminAccess>("/access", { signal })

  // updateCustomer returns the customer's ID and saved settings.
  const updateCustomer = (customerId: string, params: UpdateCustomerParams) =>
    api<CustomerSettingsResult>(`/customers/${customerId}`, {
      method: "PATCH",
      body: params,
    })

  return {
    listCustomers,
    listSharedCards,
    listExpiringCards,
    getCustomer,
    listCustomerChanges,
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
    listDisputes,
    getDispute,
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
    listPrices,
    createPrice,
    getPrice,
    updatePrice,
    getPriceHistory,
    getSubscriptionHistory,
    getSubscriptionExplain,
    previewPriceMigration,
    createPriceMigration,
    listPriceMigrations,
    cancelPriceMigration,
    getCatalogDocument,
    listUnits,
    listIncidents,
    getIncident,
    listIncidentItems,
    acknowledgeIncident,
    snoozeIncident,
    dismissIncident,
    resolveIncident,
    actOnIncident,
    getPendingActions,
    approvePendingActions,
    discardPendingActions,
    getMerchantConfiguration,
    updateMerchantConfiguration,
    getMerchantControls,
    updateMerchantControls,
    listPSPs,
    listConnections,
    listRails,
    createPSP,
    listCardVaults,
    listCardVaultStats,
    putCardVault,
    deleteCustomerPaymentMethod,
    updatePSP,
    deletePSP,
    previewPSPRouting,
    getConfig,
    getAdminAccess,
    updateCustomer,
  }
}
