import type { AdminClient } from "./api/client"
import type { AdminAPI } from "./api"
import type { createQueries } from "./queries"
import { ApiError, collectCursorPages } from "#orba/lib/api/client"

import type {
  ApprovePendingActionsParams,
  CreateCreditNoteParams,
  CreateDiscountCodeParams,
  CreateDiscountParams,
  CreatePSPParams,
  CreatePriceParams,
  CreateTaxRateParams,
  CreateWebhookEndpointParams,
  DiscardPendingActionsParams,
  DismissIncidentParams,
  IncidentActionParams,
  ResolveIncidentParams,
  RotateWebhookSecretParams,
  UpdateDiscountCodeParams,
  UpdateDiscountParams,
  UpdateMerchantConfigurationParams,
  UpdateMerchantControlsParams,
  UpdatePSPParams,
  UpdateProductParams,
  UpdateTaxRateParams,
  UpdateWebhookEndpointParams,
} from "@openrails/billing-ui/wire"

import {
  mutationOptions,
  type QueryClient,
  type QueryKey,
} from "@tanstack/react-query"
import {
  type AttemptFilters,
  type CustomerFilter,
  type PaymentFilters,
  type ProductGrant,
  type ProductRequest,
  type UsageMeterRequest,
  type SubscriptionFilters,
} from "#orba/lib/api/endpoints"
import { type Widget } from "#orba/lib/api/metrics"

import type {
  ChangeSubscriptionParams,
  Customer,
} from "@openrails/billing-ui/wire"

import type { AdminSubscription } from "#orba/lib/api/types"

const EXPORT_PAGE = 200

const collectAllCursorPages = async <T>(
  listPage: (
    limit: number,
    cursor?: string
  ) => Promise<{ data: T[]; next_cursor: string | null }>
) => {
  const rows: T[] = []
  let cursor: string | undefined
  for (;;) {
    const page = await listPage(EXPORT_PAGE, cursor)
    rows.push(...page.data)
    if (!page.next_cursor || page.data.length === 0) return rows
    cursor = page.next_cursor
  }
}

const invalidateExact = (
  queryClient: QueryClient,
  queryKey: readonly unknown[]
) => queryClient.invalidateQueries({ queryKey, exact: true })

const invalidateExactOnSuccess =
  (queryClient: QueryClient, queryKey: readonly unknown[]) => () =>
    invalidateExact(queryClient, queryKey)

const invalidateTreeOnSuccess =
  (queryClient: QueryClient, queryKey: readonly unknown[]) => () =>
    queryClient.invalidateQueries({ queryKey })

// reloadIfMoved refetches what an edit was refused for: an object another
// edit changed since it was read (revision_mismatch).
const reloadIfMoved =
  (queryClient: QueryClient, ...queryKeys: QueryKey[]) =>
  (err: unknown) => {
    if (err instanceof ApiError && err.code === "revision_mismatch") {
      void Promise.all(
        queryKeys.map((queryKey) => queryClient.invalidateQueries({ queryKey }))
      )
    }
  }

// CUSTOMER_MATCHES is how many matching customers a search offers to choose.
export const CUSTOMER_MATCHES = 8

export function createMutations(
  client: AdminClient,
  api: AdminAPI,
  queries: ReturnType<typeof createQueries>
) {
  const { selectedMerchant } = client
  const {
    cancelPriceMigration,
    cancelSubscription,
    changeSubscriptionPaymentMethod,
    changeSubscription,
    createPrice,
    createProduct,
    createPSP,
    getCustomer,
    grantProductAccess,
    listCustomers,
    listPaymentAttempts,
    listPayments,
    listSubscriptions,
    updatePSP,
    putUsageMeter,
    previewPriceMigration,
    previewSubscriptionChange,
    refundPayment,
    createPriceMigration,
    resolveIncident,
    actOnIncident,
    approvePendingActions,
    discardPendingActions,
    acknowledgeIncident,
    snoozeIncident,
    dismissIncident,
    resumeSubscription,
    revokeProductAccess,
    updateCustomer,
    updateMerchantConfiguration,
    updateMerchantControls,
    updatePrice,
    updateProduct,
    putDashboard,
    createDiscount,
    updateDiscount,
    createDiscountCode,
    updateDiscountCode,
    createCreditNote,
    createTaxRate,
    updateTaxRate,
    createWebhookEndpoint,
    updateWebhookEndpoint,
    deleteWebhookEndpoint,
    rotateWebhookSecret,
    testWebhookEndpoint,
    replayWebhookDelivery,
  } = api

  const { adminQueries, merchantQueryKeys } = queries

  // Every factory pins the selected merchant once, up front, with
  // merchantQueryKeys(). Callbacks fire after the request returns, by which time
  // the operator may have switched merchants, so a key built inside onSuccess /
  // onSettled from the live queryKeys would name the wrong merchant: the
  // initiating merchant's screens stay stale and an untouched merchant's cache is
  // invalidated. Importing the live queryKeys here is blocked by lint.
  const readOnlyNow = (queryClient: QueryClient) => (err: Error) => {
    if (err instanceof ApiError && err.merchantConfigReadOnly)
      void queryClient.invalidateQueries({
        queryKey: adminQueries.config().queryKey,
      })
  }

  // An incident acted on refreshes its page, the incident lists and the bell.
  const incidentsChanged =
    (queryClient: QueryClient, keys: ReturnType<typeof merchantQueryKeys>) =>
    () =>
      Promise.all(
        [keys.ops(), keys.notifications()].map((queryKey) =>
          queryClient.invalidateQueries({ queryKey })
        )
      )
  const adminMutations = {
    saveDashboard: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const dashboardKey = keys.dashboard()
      return mutationOptions({
        mutationKey: [...dashboardKey, "save"],
        mutationFn: (widgets: Widget[]) => putDashboard(widgets),
        onSuccess: (saved) => queryClient.setQueryData(dashboardKey, saved),
      })
    },

    // findCustomers resolves a search term to customers: one more than
    // CUSTOMER_MATCHES, so a caller can tell there are more to narrow.
    findCustomers: () => {
      const keys = merchantQueryKeys()
      const customersKey = keys.customers()
      return mutationOptions({
        mutationKey: [...customersKey, "find"],
        mutationFn: async (term: string) =>
          (await listCustomers({ search: term }, CUSTOMER_MATCHES + 1, ""))
            .data,
      })
    },
    exportCustomers: () => {
      const keys = merchantQueryKeys()
      const customersKey = keys.customers()
      return mutationOptions({
        mutationKey: [...customersKey, "export"],
        mutationFn: (filter: CustomerFilter) =>
          collectAllCursorPages<Customer>((limit, cursor) =>
            listCustomers(filter, limit, cursor ?? "")
          ),
      })
    },
    exportSubscriptions: () => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      return mutationOptions({
        mutationKey: [...subscriptionsKey, "export"],
        mutationFn: (filters: SubscriptionFilters) =>
          collectAllCursorPages<AdminSubscription>((limit, cursor) =>
            listSubscriptions(filters, limit, cursor)
          ),
      })
    },
    exportAttempts: () => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.attempts(), "export"],
        mutationFn: (filters: AttemptFilters) =>
          collectCursorPages((cursor) =>
            listPaymentAttempts(filters, { limit: EXPORT_PAGE, cursor })
          ),
      })
    },
    exportPayments: () => {
      const keys = merchantQueryKeys()
      const paymentsKey = keys.payments()
      return mutationOptions({
        mutationKey: [...paymentsKey, "export"],
        mutationFn: (filters: PaymentFilters) =>
          collectCursorPages((cursor) =>
            listPayments(filters, { limit: EXPORT_PAGE, cursor })
          ),
      })
    },
    resolveIncident: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "incidents", "resolve"],
        mutationFn: ({ id, ...body }: { id: string } & ResolveIncidentParams) =>
          resolveIncident(id, body),
        onSuccess: incidentsChanged(queryClient, keys),
      })
    },
    // An approved action may also have changed subscriptions, payments and
    // pending actions.
    actOnIncident: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "incidents", "act"],
        mutationFn: ({
          id,
          action,
          ...body
        }: { id: string; action: string } & IncidentActionParams) =>
          actOnIncident(id, action, body),
        onSuccess: () =>
          Promise.all([
            incidentsChanged(queryClient, keys)(),
            ...[
              keys.subscriptions(),
              keys.payments(),
              keys.customers(),
              [...keys.ops(), "pending-actions"],
            ].map((queryKey) => queryClient.invalidateQueries({ queryKey })),
          ]),
      })
    },
    approvePendingActions: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "pending-actions", "approve"],
        mutationFn: (body: ApprovePendingActionsParams) =>
          approvePendingActions(body),
        onSuccess: () =>
          Promise.all([
            incidentsChanged(queryClient, keys)(),
            ...[
              keys.subscriptions(),
              keys.payments(),
              keys.customers(),
              [...keys.ops(), "pending-actions"],
            ].map((queryKey) => queryClient.invalidateQueries({ queryKey })),
          ]),
      })
    },
    discardPendingActions: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "pending-actions", "discard"],
        mutationFn: (body: DiscardPendingActionsParams) =>
          discardPendingActions(body),
        onSuccess: () =>
          Promise.all([
            incidentsChanged(queryClient, keys)(),
            queryClient.invalidateQueries({
              queryKey: [...keys.ops(), "pending-actions"],
            }),
          ]),
      })
    },
    // An acknowledged incident leaves the bell; it is told again only when it
    // opens anew.
    acknowledgeIncident: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "incidents", "acknowledge"],
        mutationFn: (id: string) => acknowledgeIncident(id),
        onSuccess: incidentsChanged(queryClient, keys),
      })
    },
    // A snoozed incident hides until until (null wakes it).
    snoozeIncident: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "incidents", "snooze"],
        mutationFn: ({ id, until }: { id: string; until: string | null }) =>
          snoozeIncident(id, until),
        onSuccess: incidentsChanged(queryClient, keys),
      })
    },
    // Dismisses an incident, or one item of it, with why.
    dismissIncident: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.ops(), "incidents", "dismiss"],
        mutationFn: ({ id, ...body }: { id: string } & DismissIncidentParams) =>
          dismissIncident(id, body),
        onSuccess: incidentsChanged(queryClient, keys),
      })
    },
    refundPayment: (
      queryClient: QueryClient,
      paymentId: string,
      customerId?: string,
      subscriptionId?: string
    ) => {
      const keys = merchantQueryKeys()
      const paymentsKey = keys.payments()
      const customerKey = customerId ? keys.customer(customerId) : undefined
      const subscriptionKey = subscriptionId
        ? keys.subscription(subscriptionId)
        : undefined
      return mutationOptions({
        mutationKey: [...paymentsKey, paymentId, "refund"],
        mutationFn: ({
          amount,
          reason,
          keepAccess,
          idempotencyKey,
        }: {
          amount: string
          reason: string
          keepAccess: boolean
          idempotencyKey: string
        }) =>
          refundPayment(
            paymentId,
            amount,
            reason,
            keepAccess,
            idempotencyKey
          ),
        // Reloaded whatever the answer: one that was lost may have refunded.
        onSettled: () =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: paymentsKey }),
            ...(customerKey
              ? [queryClient.invalidateQueries({ queryKey: customerKey })]
              : []),
            ...(subscriptionKey
              ? [queryClient.invalidateQueries({ queryKey: subscriptionKey })]
              : []),
          ]),
      })
    },
    cancelSubscription: (
      queryClient: QueryClient,
      subscriptionId: string,
      customerId?: string
    ) => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      const customerKey = customerId ? keys.customer(customerId) : undefined
      return mutationOptions({
        mutationKey: [...subscriptionsKey, subscriptionId, "cancel"],
        mutationFn: ({
          reason,
          revokeAccess,
          stopDunning,
        }: {
          reason: string
          revokeAccess: boolean
          stopDunning?: boolean
        }) =>
          cancelSubscription(subscriptionId, reason, revokeAccess, stopDunning),
        onSuccess: () =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: subscriptionsKey }),
            ...(customerKey
              ? [queryClient.invalidateQueries({ queryKey: customerKey })]
              : []),
          ]),
      })
    },
    resumeSubscription: (
      queryClient: QueryClient,
      subscriptionId: string,
      customerId?: string
    ) => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      const customerKey = customerId ? keys.customer(customerId) : undefined
      return mutationOptions({
        mutationKey: [...subscriptionsKey, subscriptionId, "resume"],
        mutationFn: () => resumeSubscription(subscriptionId),
        onSuccess: () =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: subscriptionsKey }),
            ...(customerKey
              ? [queryClient.invalidateQueries({ queryKey: customerKey })]
              : []),
          ]),
      })
    },
    changeSubscriptionPaymentMethod: (
      queryClient: QueryClient,
      subscriptionId: string,
      customerId?: string
    ) => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      const customerKey = customerId ? keys.customer(customerId) : undefined
      return mutationOptions({
        mutationKey: [...subscriptionsKey, subscriptionId, "payment-method"],
        mutationFn: (paymentMethodId: string | null) =>
          changeSubscriptionPaymentMethod(subscriptionId, paymentMethodId),
        onSuccess: () =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: subscriptionsKey }),
            ...(customerKey
              ? [queryClient.invalidateQueries({ queryKey: customerKey })]
              : []),
          ]),
      })
    },
    previewSubscriptionChange: (subscriptionId: string) => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      return mutationOptions({
        mutationKey: [...subscriptionsKey, subscriptionId, "change", "preview"],
        mutationFn: (change: ChangeSubscriptionParams) =>
          previewSubscriptionChange(subscriptionId, change),
      })
    },
    changeSubscription: (
      queryClient: QueryClient,
      subscriptionId: string,
      customerId?: string
    ) => {
      const keys = merchantQueryKeys()
      const subscriptionsKey = keys.subscriptions()
      const customerKey = customerId ? keys.customer(customerId) : undefined
      const paymentsKey = keys.payments()
      return mutationOptions({
        mutationKey: [...subscriptionsKey, subscriptionId, "change"],
        mutationFn: (request: {
          change: ChangeSubscriptionParams
          idempotencyKey: string
        }) =>
          changeSubscription(
            subscriptionId,
            request.change,
            request.idempotencyKey
          ),
        onSuccess: () =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: subscriptionsKey }),
            queryClient.invalidateQueries({ queryKey: paymentsKey }),
            ...(customerKey
              ? [queryClient.invalidateQueries({ queryKey: customerKey })]
              : []),
          ]),
      })
    },
    grantCustomerProductAccess: (
      queryClient: QueryClient,
      customerId: string
    ) => {
      const keys = merchantQueryKeys()
      const customerKey = keys.customer(customerId)
      return mutationOptions({
        mutationKey: [...customerKey, "product-access", "grant"],
        mutationFn: (grant: ProductGrant) =>
          grantProductAccess(customerId, grant),
        onSuccess: invalidateTreeOnSuccess(queryClient, customerKey),
      })
    },
    revokeCustomerProductAccess: (
      queryClient: QueryClient,
      customerId: string
    ) => {
      const keys = merchantQueryKeys()
      const customerKey = keys.customer(customerId)
      return mutationOptions({
        mutationKey: [...customerKey, "product-access", "revoke"],
        mutationFn: ({
          grantId,
          reason,
        }: {
          grantId: string
          reason: string
        }) => revokeProductAccess(grantId, reason),
        onSuccess: invalidateTreeOnSuccess(queryClient, customerKey),
      })
    },
    createProduct: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "products", "create"],
        mutationFn: (product: ProductRequest) => createProduct(product),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
      })
    },
    updateProduct: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "products", "update"],
        mutationFn: ({
          id,
          product,
        }: {
          id: string
          product: UpdateProductParams
        }) => updateProduct(id, product),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
        onError: reloadIfMoved(queryClient, keys.catalog()),
      })
    },
    setProductActive: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "products", "set-active"],
        mutationFn: ({
          id,
          active,
          revision,
        }: {
          id: string
          active: boolean
          revision: number
        }) =>
          updateProduct(id, { archived: !active, expected_revision: revision }),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
        onError: reloadIfMoved(queryClient, keys.catalog()),
      })
    },
    createPrice: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "prices", "create"],
        mutationFn: (price: CreatePriceParams) => createPrice(price),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
      })
    },
    setPriceActive: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "prices", "set-active"],
        mutationFn: ({
          id,
          active,
          revision,
        }: {
          id: string
          active: boolean
          revision: number
        }) =>
          updatePrice(id, { archived: !active, expected_revision: revision }),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
        onError: reloadIfMoved(queryClient, keys.catalog()),
      })
    },
    putUsageMeter: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const metersKey = keys.usageMeters()
      return mutationOptions({
        mutationKey: [...metersKey, "put"],
        mutationFn: ({
          key,
          meter,
        }: {
          key: string
          meter: UsageMeterRequest
        }) => putUsageMeter(key, meter),
        onSuccess: (_result, { key }) =>
          Promise.all([
            queryClient.invalidateQueries({ queryKey: metersKey }),
            queryClient.invalidateQueries({
              queryKey: keys.usageMeter(key),
            }),
          ]),
        onError: reloadIfMoved(queryClient, metersKey),
      })
    },
    previewPriceChange: () => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "prices", "preview-change"],
        mutationFn: ({
          productKey,
          priceKey,
        }: {
          productKey: string
          priceKey: string
        }) => previewPriceMigration(productKey, priceKey),
      })
    },
    changePrice: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "prices", "change"],
        mutationFn: async ({
          price,
          migration,
        }: {
          price: CreatePriceParams
          migration?: {
            productKey: string
            priceKey: string
            effectiveAt: string
          }
        }) => {
          const created = await createPrice(price)
          if (migration) {
            await createPriceMigration(
              migration.productKey,
              migration.priceKey,
              created.id,
              migration.effectiveAt
            )
          }
          return created
        },
        // The price can be created before scheduling fails. Always refresh so
        // the UI reflects that partial server-side success, or the key's
        // current revision after a revision_mismatch.
        onSettled: invalidateTreeOnSuccess(queryClient, keys.catalog()),
      })
    },
    cancelPriceMigration: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.catalog(), "price-migrations", "cancel"],
        mutationFn: (migrationId: string) => cancelPriceMigration(migrationId),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.catalog()),
      })
    },
    // Merchant-config edits: a refused revision means the form is stale, so
    // reload either way, the catalog's copy of the merchant's units with it;
    // merchant_config_read_only rereads the capabilities so the console
    // turns read-only.
    updateMerchantConfiguration: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "update"],
        mutationFn: (update: UpdateMerchantConfigurationParams) =>
          updateMerchantConfiguration(update),
        onSettled: () =>
          Promise.all([
            invalidateExact(queryClient, keys.settings()),
            invalidateExact(queryClient, [...keys.catalog(), "units"]),
          ]),
        onError: readOnlyNow(queryClient),
      })
    },
    updateMerchantControls: (queryClient: QueryClient) => {
      const merchant = selectedMerchant()
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "controls", "update"],
        retry: false,
        gcTime: 0,
        mutationFn: (update: UpdateMerchantControlsParams) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return updateMerchantControls(update)
        },
        onSettled: () =>
          Promise.all([
            invalidateExact(queryClient, [...keys.settings(), "controls"]),
            queryClient.invalidateQueries({
              queryKey: [...keys.ops(), "pending-actions"],
            }),
          ]),
      })
    },
    createPSP: (queryClient: QueryClient) => {
      const merchant = selectedMerchant()
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "psps", "create"],
        retry: false,
        gcTime: 0,
        mutationFn: (psp: CreatePSPParams) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return createPSP(psp)
        },
        onSettled: invalidateExactOnSuccess(queryClient, [
          ...keys.settings(),
          "psps",
        ]),
        onError: readOnlyNow(queryClient),
      })
    },
    // Rotation, settings and archiving: one PATCH at the revision the caller
    // read. A refused revision reloads the list.
    updatePSP: (queryClient: QueryClient) => {
      const merchant = selectedMerchant()
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "psps", "update"],
        retry: false,
        gcTime: 0,
        mutationFn: ({ id, psp }: { id: string; psp: UpdatePSPParams }) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return updatePSP(id, psp)
        },
        onSettled: invalidateExactOnSuccess(queryClient, [
          ...keys.settings(),
          "psps",
        ]),
        onError: readOnlyNow(queryClient),
      })
    },
    setCreditLimit: () => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "customer-controls", "credit-limit"],
        // inherit drops the customer's own limit for the merchant's default.
        mutationFn: ({
          customerId,
          currency,
          amount,
          inherit,
          reason,
        }: {
          customerId: string
          currency: string
          amount: string
          inherit?: boolean
          reason: string
        }) =>
          updateCustomer(customerId, {
            credit_limits: [{ currency, amount, ...(inherit && { inherit }) }],
            reason,
          }),
      })
    },
    lookupCustomerControls: () => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.settings(), "customer-controls", "lookup"],
        mutationFn: async ({
          customerId,
          currency,
        }: {
          customerId: string
          currency: string
        }) => {
          const { settings, payment_summaries } = await getCustomer(
            customerId
          ).catch((err) => {
            if (err instanceof ApiError && err.status === 404)
              throw new Error("No customer has this ID")
            throw err
          })
          const code = currency.toUpperCase()
          const summary = payment_summaries.find((s) => s.currency === code)
          return {
            currency: code,
            creditLimit:
              settings.credit_limits.find((l) => l.currency === code)?.amount ??
              "0",
            netPaid: summary?.net_paid_amount ?? "0",
            firstPaidAt: summary?.first_paid_at ?? null,
          }
        },
      })
    },
    createDiscount: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.discounts(), "create"],
        mutationFn: ({
          body,
          idempotencyKey,
        }: {
          body: CreateDiscountParams
          idempotencyKey?: string
        }) => createDiscount(body, idempotencyKey),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.discounts()),
      })
    },
    updateDiscount: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.discounts(), "update"],
        mutationFn: ({
          id,
          body,
        }: {
          id: string
          body: UpdateDiscountParams
        }) => updateDiscount(id, body),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.discounts()),
      })
    },
    createDiscountCode: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.discountCodes(), "create"],
        mutationFn: ({
          body,
          idempotencyKey,
        }: {
          body: CreateDiscountCodeParams
          idempotencyKey?: string
        }) => createDiscountCode(body, idempotencyKey),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.discountCodes()),
      })
    },
    updateDiscountCode: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.discountCodes(), "update"],
        mutationFn: ({
          id,
          body,
        }: {
          id: string
          body: UpdateDiscountCodeParams
        }) => updateDiscountCode(id, body),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.discountCodes()),
      })
    },
    createCreditNote: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.creditNotes(), "create"],
        retry: false,
        mutationFn: ({
          body,
          idempotencyKey,
        }: {
          body: CreateCreditNoteParams
          idempotencyKey: string
        }) => createCreditNote(body, idempotencyKey),
        onSuccess: async (creditNote) => {
          await Promise.all([
            queryClient.invalidateQueries({ queryKey: keys.creditNotes() }),
            queryClient.invalidateQueries({ queryKey: keys.invoices() }),
            queryClient.invalidateQueries({
              queryKey: keys.customer(creditNote.customer_id),
            }),
            queryClient.invalidateQueries({ queryKey: keys.payments() }),
          ])
        },
      })
    },
    createTaxRate: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.taxRates(), "create"],
        mutationFn: ({
          body,
          idempotencyKey,
        }: {
          body: CreateTaxRateParams
          idempotencyKey?: string
        }) => createTaxRate(body, idempotencyKey),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.taxRates()),
      })
    },
    updateTaxRate: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.taxRates(), "update"],
        mutationFn: ({
          id,
          body,
        }: {
          id: string
          body: UpdateTaxRateParams
        }) => updateTaxRate(id, body),
        onSuccess: invalidateTreeOnSuccess(queryClient, keys.taxRates()),
      })
    },
    createWebhookEndpoint: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const merchant = selectedMerchant()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "create"],
        retry: false,
        gcTime: 0,
        mutationFn: (body: CreateWebhookEndpointParams) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return createWebhookEndpoint(body)
        },
        onSuccess: invalidateTreeOnSuccess(
          queryClient,
          keys.webhookEndpoints()
        ),
        onError: readOnlyNow(queryClient),
      })
    },
    updateWebhookEndpoint: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const merchant = selectedMerchant()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "update"],
        retry: false,
        mutationFn: ({
          id,
          body,
        }: {
          id: string
          body: UpdateWebhookEndpointParams
        }) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return updateWebhookEndpoint(id, body)
        },
        onSuccess: invalidateTreeOnSuccess(
          queryClient,
          keys.webhookEndpoints()
        ),
        onError: readOnlyNow(queryClient),
      })
    },
    deleteWebhookEndpoint: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const merchant = selectedMerchant()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "delete"],
        retry: false,
        mutationFn: (id: string) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return deleteWebhookEndpoint(id)
        },
        onSuccess: invalidateTreeOnSuccess(
          queryClient,
          keys.webhookEndpoints()
        ),
        onError: readOnlyNow(queryClient),
      })
    },
    rotateWebhookSecret: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      const merchant = selectedMerchant()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "rotate-secret"],
        retry: false,
        gcTime: 0,
        mutationFn: ({
          id,
          body,
        }: {
          id: string
          body?: RotateWebhookSecretParams
        }) => {
          if (selectedMerchant() !== merchant)
            throw new Error("Merchant changed; reopen this form before saving")
          return rotateWebhookSecret(id, body)
        },
        onSuccess: invalidateTreeOnSuccess(
          queryClient,
          keys.webhookEndpoints()
        ),
        onError: readOnlyNow(queryClient),
      })
    },
    testWebhookEndpoint: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "test"],
        retry: false,
        mutationFn: (id: string) => testWebhookEndpoint(id),
        onSuccess: (_delivery, id) =>
          queryClient.invalidateQueries({
            queryKey: [...keys.webhookEndpoints(), id, "deliveries"],
          }),
        onError: readOnlyNow(queryClient),
      })
    },
    replayWebhookDelivery: (queryClient: QueryClient) => {
      const keys = merchantQueryKeys()
      return mutationOptions({
        mutationKey: [...keys.webhookEndpoints(), "replay"],
        retry: false,
        mutationFn: ({
          endpointId,
          deliveryId,
        }: {
          endpointId: string
          deliveryId: string
        }) => replayWebhookDelivery(endpointId, deliveryId),
        onSuccess: (_delivery, { endpointId }) =>
          queryClient.invalidateQueries({
            queryKey: [...keys.webhookEndpoints(), endpointId, "deliveries"],
          }),
        onError: readOnlyNow(queryClient),
      })
    },
  }
  return { adminMutations }
}
