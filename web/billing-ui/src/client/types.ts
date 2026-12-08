// Wire types of the OpenRails customer surface (`/billing/v1/me/*`) and public
// catalog, validated at the boundary. Money and meter quantities are exact
// major-unit decimal strings ("9.99", "10", "0.25"); maximum decimal places
// come from GET /config's currencies (and GET /me/config for merchant units).
// Fixtures: the repository's canonical testdata/wire.
import { z } from "zod"

import { pspConfigSchema } from "../psp"

import type { CardEntry } from "../lib/card-entry"
import { isAmount } from "../lib/money"

import type * as wire from "./generated/wire"

const amount = z.string().refine(isAmount, "amount must be a decimal string")
const time = z.string()

/** One page of a cursor list; `next_cursor` is null on the last page. */
export const listPageSchema = <T extends z.ZodType>(item: T) =>
  z.object({
    data: z
      .array(item)
      .nullish()
      .transform((v) => v ?? []),
    has_more: z
      .boolean()
      .nullish()
      .transform((v) => v ?? false),
    next_cursor: z
      .string()
      .nullish()
      .transform((v) => v ?? null),
  })

export interface ListPage<T> {
  data: T[]
  has_more: boolean
  next_cursor: string | null
}

export const subscriptionStatusSchema = z.string()
/** `active | past_due | ended`; kept open for new values. */
export type SubscriptionStatus = "active" | "past_due" | "ended" | (string & {})

export const subscriptionSubStatusSchema = z.string()
/** Granular detail within `status` (null on `active`); kept open for new values. */
export type SubscriptionSubStatus =
  | "retrying"
  | "awaiting_method"
  | "resumed_backlog"
  | "issuer_deferred"
  | "user_cancel"
  | "merchant_cancel"
  | "dunning_exhausted"
  | "unpaid_cutoff"
  | "provider_ended"
  | "chargeback"
  | "refund"
  | "upgrade"
  | "legacy_unknown"
  | (string & {})

export const subscriptionSyncStatusSchema = z.string()
/** Orthogonal provider verification state: `verified | unverified | unconfirmed`. */
export type SubscriptionSyncStatus =
  | "verified"
  | "unverified"
  | "unconfirmed"
  | (string & {})

/** The provider that owns and runs a provider price. */
export const priceProviderSchema = z.object({
  psp_id: z.string(),
  access_duration_default: z.boolean().optional(),
  drift: z
    .array(
      z.object({
        field: z.string(),
        openrails_value: z.string(),
        remote_value: z.string(),
      })
    )
    .nullish(),
  psp: z.string(),
  rail: z.string(),
  /** The provider's identifiers; empty in a buyer's view. */
  ids: z.record(z.string(), z.string()).nullish(),
  /** `unknown | in_sync | drifted | missing | sync_disabled`, after a verifying read. */
  sync_status: z.string().nullish(),
})

/** The shared identity of a catalog price, embedded in a product. */
const priceIdentitySchema = z.object({
  id: z.string(),
  key: z.string(),
  revision: z.number().int().nonnegative(),
  version: z.number().int().nonnegative(),
  product_id: z.string(),
  archived: z.boolean(),
  created_at: time,
  updated_at: time,
})

const fixedPriceTermsSchema = z.object({
  unit_amount: amount,
  customer_amount: z
    .object({ min_amount: amount, max_amount: amount })
    .nullish(),
  access_duration_hours: z.number().nullable(),
  billing_interval_hours: z.number().nullable(),
  billing_interval_months: z.number().int().positive().nullish(),
  quantity: z
    .object({
      min: z.number().int().positive(),
      max: z.number().int().positive(),
    })
    .nullish(),
  sell_via: z.array(z.string()).nullish(),
})

const fixedPriceSchema = priceIdentitySchema.extend({
  kind: z.literal("fixed"),
  currency: z.string(),
  fixed: fixedPriceTermsSchema,
  provider: priceProviderSchema.nullish(),
  solana_plan: z.string().nullish(),
})

const meteredPriceSchema = priceIdentitySchema.extend({
  kind: z.literal("metered"),
  currency: z.string().optional(),
  provider: z.null().optional(),
  solana_plan: z.null().optional(),
  metered: z.object({
    meter: z.string(),
    filter: z.record(z.string(), z.array(z.string())).optional(),
    pricing: z.object({
      model: z.enum(["per_unit", "tiered", "package", "dynamic"]),
      per_unit: z
        .object({
          unit_amount: amount.optional(),
          divide_by: z.number().optional(),
          round: z.enum(["down", "half_up", "up"]).optional(),
          maximum_amount: amount.optional(),
          matrix: z
            .object({
              dimension: z.string(),
              cells: z
                .record(
                  z.string(),
                  z.object({
                    unit_amount: amount,
                    maximum_amount: amount.optional(),
                  })
                )
                .nullable(),
            })
            .optional(),
        })
        .optional(),
      tiered: z
        .object({
          mode: z.enum(["graduated", "volume"]).optional(),
          tiers: z
            .array(
              z.object({
                up_to: z.number().nullable(),
                unit_amount: amount.optional(),
                flat_amount: amount.optional(),
              })
            )
            .optional(),
        })
        .optional(),
      package: z
        .object({
          amount: amount.optional(),
          package_size: z.number().optional(),
          free_units: z.number().optional(),
        })
        .optional(),
    }),
  }),
})

export const priceSchema = z.discriminatedUnion("kind", [
  fixedPriceSchema,
  meteredPriceSchema,
])
export type Price = z.infer<typeof priceSchema>
export type FixedPrice = z.infer<typeof fixedPriceSchema>

export const subscriptionProductSchema = z.object({
  id: z.string(),
  key: z.string().nullish(),
  revision: z.number().int().nonnegative().optional(),
  display_name: z.string().nullish(),
  description: z.string().nullish(),
  tier_group: z.string().nullish(),
  tier_rank: z.number().nullish(),
})
export type SubscriptionProduct = z.infer<typeof subscriptionProductSchema>

export const cardSummarySchema = z.object({
  brand: z.string().nullish(),
  last4: z.string().nullish(),
  exp_month: z.number().nullish(),
  exp_year: z.number().nullish(),
})
export type CardSummary = z.infer<typeof cardSummarySchema>

export const paymentRecoverySchema = z.object({
  last_failure_reason: z.string().nullish(),
  retryable: z.boolean(),
  blocked_reason: z.string().nullish(),
  /** An engine-owned subscription's unpaid renewal: the invoice to pay. */
  invoice_id: z.string().nullish(),
})
export type PaymentRecovery = z.infer<typeof paymentRecoverySchema>

/**
 * What the customer completes before an action or payment can finish:
 * `authenticate` runs the PSP's own script with `payload` (Stripe.js
 * `handleNextAction` with `client_secret`), then the payable is confirmed;
 * `redirect_to_url` leaves for `url`; with `solana_sign_transactions` the
 * wallet signs and sends `transactions` in order and the action is repeated
 * with the last signature. `capture` initializes vendor-owned card fields
 * from the scoped payload, then confirms the pending payment method with
 * the vendor session token. Capturing never charges the card.
 */
export const nextActionSchema = z.object({
  type: z.string(),
  url: z.string().nullish(),
  psp_id: z.string().nullish(),
  transactions: z.array(z.string()).nullish(),
  payload: z.record(z.string(), z.string()).nullish(),
})
export type NextAction = z.infer<typeof nextActionSchema>

/**
 * A declined renewal being collected. `retries_left` and `final_retry_at`
 * follow the merchant's dunning policy; both are null when the provider runs
 * the retries. While `waiting_for_new_card`, nothing is charged until the card
 * is replaced, and the subscription ends at `final_retry_at`.
 */
export const subscriptionDunningSchema = z.object({
  /** Operating-mode hold; dates remain the planned schedule while paused. */
  paused: z.boolean(),
  pause_reason: z.string().nullish(),
  /** The renewal invoice the case runs on: its schedule lives there. */
  invoice_id: z.string().nullish(),
  attempts: z.number(),
  retries_left: z.number().nullish(),
  next_retry_at: time.nullish(),
  final_retry_at: time.nullish(),
  waiting_for_new_card: z.boolean(),
  last_failure_reason: z.string().nullish(),
})
export type SubscriptionDunning = z.infer<typeof subscriptionDunningSchema>

export const subscriptionSchema = z.object({
  id: z.string(),
  status: subscriptionStatusSchema,
  sub_status: subscriptionSubStatusSchema.nullish(),
  sync_status: subscriptionSyncStatusSchema.nullish(),
  cancel_at_period_end: z.boolean().nullish(),
  rail: z.string().nullish(),
  product_id: z.string().nullish(),
  price_id: z.string().nullish(),
  /** Seats of a per-seat price; null otherwise. */
  quantity: z.number().nullish(),
  psp_id: z.string().nullish(),
  /** `engine | nmi_schedule | provider` */
  collection_policy: z.string().nullish(),
  /** The subscription's own card; null follows the default card. */
  payment_method_id: z.string().nullish(),
  started_at: time.nullish(),
  ended_at: time.nullish(),
  current_period_starts_at: time.nullish(),
  current_period_ends_at: time.nullish(),
  canceled_at: time.nullish(),
  cancel_type: z.string().nullish(),
  resumable: z.boolean().nullish(),
  cancel_scheduled: z.boolean().nullish(),
  /** `reversible | destructive | external_portal` */
  cancel_mode: z.string().nullish(),
  cancel_portal_url: z.string().nullish(),
  access: z.object({ starts_at: time, ends_at: time.nullish() }).nullish(),
  /** Null unless the subscription is `past_due`. */
  dunning: subscriptionDunningSchema.nullish(),
  price: fixedPriceSchema.nullish(),
  product: subscriptionProductSchema.nullish(),
  /** The change waiting for the next renewal, with its price and product. */
  scheduled_change: z
    .object({
      price_id: z.string(),
      quantity: z.number().nullish(),
      effective_at: time,
      /** `change | migration` */
      source: z.string(),
      price: fixedPriceSchema.nullish(),
      product: subscriptionProductSchema.nullish(),
    })
    .nullish(),
  card: cardSummarySchema.nullish(),
  recovery: paymentRecoverySchema.nullish(),
  /** Set on an action's answer when the rail needs the customer's step. */
  next_action: nextActionSchema.nullish(),
  created_at: time.nullish(),
  updated_at: time.nullish(),
})
export type Subscription = z.infer<typeof subscriptionSchema> & {
  status: SubscriptionStatus
  sub_status?: SubscriptionSubStatus | null
  sync_status?: SubscriptionSyncStatus | null
}

export const billingDetailsSchema = z.object({
  name: z.string().nullish(),
  email: z.string().nullish(),
  phone: z.string().nullish(),
  address: z
    .object({
      line1: z.string().nullish(),
      line2: z.string().nullish(),
      city: z.string().nullish(),
      state: z.string().nullish(),
      postal_code: z.string().nullish(),
      country: z.string().nullish(),
    })
    .nullish(),
})
export type BillingDetails = z.infer<typeof billingDetailsSchema>

export const paymentMethodSchema = z.object({
  id: z.string(),
  /** `requires_action` while vendor card entry or bank authentication waits. */
  status: z.string().nullish(),
  /** Orthogonal provider verification standing: `verified`, `unverified`, or `unconfirmed`. */
  sync_status: z.enum(["verified", "unverified", "unconfirmed"]).nullish(),
  /** Vendor card capture or the bank's authentication of a card being saved. */
  next_action: z
    .object({
      type: z.string(),
      psp_id: z.string().nullish(),
      payload: z.record(z.string(), z.string()).nullish(),
    })
    .nullish(),
  rail: z.string().nullish(),
  /** The PSP whose own vault holds the card, the only one that charges it; null for a neutral vault's card. */
  psp_id: z.string().nullish(),
  card: cardSummarySchema.nullish(),
  billing_details: billingDetailsSchema.nullish(),
  /** Kept for one-click buys; a card stored only for a subscription is not. */
  reusable: z.boolean().nullish(),
  /** Making the card a default would be accepted. */
  default_eligible: z.boolean(),
  health: z
    .object({
      /** `valid | expiring_soon | expired` */
      expiry_status: z.string().nullish(),
      last_charged_at: time.nullish(),
      last_charge_outcome: z.string().nullish(),
      active: z.boolean().nullish(),
    })
    .nullish(),
  subscriptions: z
    .array(
      z.object({
        id: z.string(),
        display_name: z.string().nullish(),
      })
    )
    .nullish(),
  /** The customer's default card: it pays their usage invoices. */
  default: z.boolean().nullish(),
  created_at: time.nullish(),
})
export type PaymentMethod = z.infer<typeof paymentMethodSchema>

/** Why the latest payment attempt failed, in the customer's words. */
export const paymentFailureSchema = z.object({
  reason: z.string(),
  message: z.string(),
  field: z.string().nullish(),
})
export type PaymentFailure = z.infer<typeof paymentFailureSchema>

/**
 * One line of an invoice. A purchased line names its price and product; a
 * usage invoice's line names its accrual source (`metered:<meter>`) instead.
 */
export const invoiceLineSchema = z.object({
  id: z.string(),
  price_id: z.string().nullish(),
  product_id: z.string().nullish(),
  source: z.string().nullish(),
  description: z.string(),
  quantity: z.number().nullish(),
  unit_amount: amount,
  amount: amount,
  billing_interval_hours: z.number().nullish(),
  billing_interval_months: z.number().int().positive().nullish(),
  access_duration_hours: z.number().nullish(),
  subscription_id: z.string().nullish(),
  entitlement_grant_id: z.string().nullish(),
})
export type InvoiceLine = z.infer<typeof invoiceLineSchema>

/**
 * A bill: a completed checkout's (`origin: checkout`), the merchant's
 * (`origin: merchant`), a subscription's renewal (`origin: subscription`) or
 * usage billed in arrears (`origin: usage`), with frozen lines and total, read
 * and paid by its own customer. `status` is the invoice's (`draft | open |
 * paid | void | uncollectible`; a usage invoice is a draft while its period
 * runs); `payment.status`
 * its payment's (`requires_payment_method | requires_action | processing |
 * succeeded`).
 */
export const shippingAddressSchema = z.object({
  recipient_name: z.string().optional(),
  line1: z.string(),
  line2: z.string().optional(),
  city: z.string(),
  state: z.string().optional(),
  postal_code: z.string().optional(),
  country: z.string(),
  phone: z.string().optional(),
})
export type ShippingAddress = z.infer<typeof shippingAddressSchema>

export const deliveryEstimateSchema = z.object({
  handling_days_min: z.number().int().optional(),
  handling_days_max: z.number().int().optional(),
  transit_days_min: z.number().int().optional(),
  transit_days_max: z.number().int().optional(),
  estimated_delivery_min: z.string().optional(),
  estimated_delivery_max: z.string().optional(),
  guaranteed: z.boolean().optional(),
})
export type DeliveryEstimate = z.infer<typeof deliveryEstimateSchema>

export const shippingQuotedOptionSchema = z.object({
  option_id: z.string(),
  code: z.string(),
  display_name: z.string(),
  description: z.string().optional(),
  carrier: z.string().optional(),
  service: z.string().optional(),
  amount,
  delivery_estimate: deliveryEstimateSchema.nullish(),
  provider_ref: z.string().optional(),
})
export type ShippingQuotedOption = z.infer<typeof shippingQuotedOptionSchema>

export const shippingSnapshotSchema = z.object({
  provider: z.enum(["none", "manual", "external"]),
  quote_id: z.string().nullish(),
  shipping_rate_id: z.string().nullish(),
  option_id: z.string(),
  code: z.string(),
  display_name: z.string(),
  description: z.string().nullish(),
  carrier: z.string().nullish(),
  service: z.string().nullish(),
  amount,
  original_amount: amount.nullish(),
  free_shipping: z.boolean().optional(),
  delivery_estimate: deliveryEstimateSchema.nullish(),
  provider_ref: z.string().nullish(),
})
export type ShippingSnapshot = z.infer<typeof shippingSnapshotSchema>

export const postalAddressSchema = z.object({
  line1: z.string(),
  line2: z.string().optional(),
  city: z.string().optional(),
  state: z.string().optional(),
  postal_code: z.string().optional(),
  country: z.string(),
})
export type PostalAddress = z.infer<typeof postalAddressSchema>

export const customerAddressSchema = z.object({
  id: z.string(),
  customer_id: z.string(),
  label: z.string().nullish(),
  recipient_name: z.string(),
  phone: z.string().nullish(),
  address: postalAddressSchema,
  default: z.boolean(),
  created_at: time,
  updated_at: time,
})
export type CustomerAddress = z.infer<typeof customerAddressSchema>

export const customerAddressListSchema = z.object({
  items: z.array(customerAddressSchema).nullish().transform((v) => v ?? []),
  default_address_id: z.string().nullish(),
})
export type CustomerAddressList = z.infer<typeof customerAddressListSchema>

export const discountKindSchema = z.enum(["percent", "fixed", "free_shipping"])
export type DiscountKind = z.infer<typeof discountKindSchema>

export const discountDurationSchema = z.enum(["once", "repeating", "forever"])
export type DiscountDuration = z.infer<typeof discountDurationSchema>

export const discountSnapshotSchema = z.object({
  discount_id: z.string(),
  discount_code_id: z.string().nullish(),
  code: z.string().nullish(),
  name: z.string(),
  kind: discountKindSchema,
  percent_bps: z.number().int().nullish(),
  amount: amount.nullish(),
  currency: z.string().nullish(),
  duration: discountDurationSchema,
  duration_cycles: z.number().int().nullish(),
})
export type DiscountSnapshot = z.infer<typeof discountSnapshotSchema>

export const discountSchema = z.object({
  id: z.string(),
  name: z.string(),
  kind: discountKindSchema,
  percent_bps: z.number().int().nullish(),
  amount: amount.nullish(),
  currency: z.string().nullish(),
  duration: discountDurationSchema,
  duration_cycles: z.number().int().nullish(),
  applies_to_product_ids: z.array(z.string()).nullish(),
  applies_to_price_ids: z.array(z.string()).nullish(),
  min_subtotal: amount.nullish(),
  min_subtotal_currency: z.string().nullish(),
  first_time_only: z.boolean(),
  max_redemptions: z.number().int().nullish(),
  max_redemptions_per_customer: z.number().int().nullish(),
  times_redeemed: z.number().int(),
  redeem_by: time.nullish(),
  status: z.enum(["active", "archived"]),
  created_at: time,
  updated_at: time,
  archived_at: time.nullish(),
})
export type Discount = z.infer<typeof discountSchema>

export const customerDiscountStatusSchema = z.enum([
  "active",
  "redeemed",
  "expired",
  "revoked",
])
export type CustomerDiscountStatus = z.infer<
  typeof customerDiscountStatusSchema
>

export const customerDiscountSchema = z.object({
  id: z.string(),
  customer_id: z.string(),
  discount_id: z.string(),
  discount_code_id: z.string().nullish(),
  discount: discountSchema.nullish(),
  status: customerDiscountStatusSchema,
  source: z.enum(["staff", "claim_link"]),
  claimed_via: z.string().nullish(),
  expires_at: time.nullish(),
  checkout_session_id: z.string().nullish(),
  invoice_id: z.string().nullish(),
  redeemed_at: time.nullish(),
  revoked_at: time.nullish(),
  created_at: time,
  updated_at: time,
})
export type CustomerDiscount = z.infer<typeof customerDiscountSchema>

export const invoiceSchema = z.object({
  id: z.string(),
  checkout_session_id: z.string().nullish(),
  customer_id: z.string(),
  origin: z.string(),
  /** Only `engine` invoices accept generic payment commands. */
  collection_owner: z.string().nullish(),
  /** `charge_automatically` (charged when due, then retried) or `send_invoice`. */
  collection_method: z.string(),
  collection_psp_id: z.string().nullish(),
  /** The provider bill a provider-run invoice records; null otherwise. */
  source: z.object({ kind: z.string(), key: z.string() }).nullish(),
  status: z.string(),
  number: z.number().int().nullish(),
  currency: z.string(),
  subtotal: amount.optional(),
  discount_amount: amount.optional(),
  discount: discountSnapshotSchema.nullish(),
  shipping_address: shippingAddressSchema.nullish(),
  billing_address: shippingAddressSchema.nullish(),
  shipping_option: shippingSnapshotSchema.nullish(),
  shipping_amount: amount.optional(),
  shipping_provider: z.enum(["none", "manual", "external"]).optional(),
  tax_amount: amount.optional(),
  total: amount,
  lines: z.array(invoiceLineSchema),
  payment: z.object({
    status: z.string(),
    next_action: nextActionSchema.nullish(),
    last_payment_error: paymentFailureSchema.nullish(),
    payment_method_id: z.string().nullish(),
    payment_id: z.string().nullish(),
  }),
  payment_options: z
    .array(
      z.object({
        psp_id: z.string(),
        rail: z.string(),
        accepts: z.array(z.string()),
        saved_payment_method_ids: z.array(z.string()).optional(),
        /** The invoice's failed payments through the PSP. */
        failed_attempts: z
          .number()
          .nullish()
          .transform((v) => v ?? 0),
        /** What the customer must add before the PSP takes the invoice. */
        requires: z.array(z.string()).optional(),
        /** Marks a revealed fallback option configured in merchant checkout.fallbacks. */
        fallback: z.boolean().optional(),
      })
    )
    .nullish()
    .transform((v) => v ?? []),
  /** Where the customer pays the invoice; only on the answer that made it. */
  pay_url: z.string().nullish(),
  /** When the pay URL stops working; null without one. */
  pay_url_expires_at: time.nullish(),
  /** The merchant's page frames the pay URL. */
  embedded: z
    .boolean()
    .nullish()
    .transform((v) => v ?? false),
  /** Where a merchant invoice's pay URL returns. */
  success_url: z.string().nullish(),
  cancel_url: z.string().nullish(),
  saved_payment_methods: z
    .boolean()
    .nullish()
    .transform((v) => v ?? false),
  renewal: z
    .object({
      subscription_id: z.string(),
      period_starts_at: time,
      period_ends_at: time,
      due_at: time,
    })
    .nullish(),
  /**
   * A usage invoice's period, when it is due and how much of it is paid (a
   * funded balance and remittances pay part of it). `delinquent`: overdue
   * past grace, so new usage in its currency is refused until it is paid.
   */
  usage: z
    .object({
      period_starts_at: time,
      period_ends_at: time,
      due_at: time,
      amount_paid: amount,
      amount_due: amount,
      collection_method: z.string(),
      next_collection_attempt_at: time.nullish(),
      po_number: z.string().nullish(),
      memo: z.string().nullish(),
      delinquent: z.boolean(),
    })
    .nullish(),
  completed_at: time.nullish(),
  voided_at: time.nullish(),
  uncollectible_at: time.nullish(),
  created_at: time,
})
/** `draft | open | paid | void | uncollectible`; kept open for new values. */
export type InvoiceStatus =
  | "draft"
  | "open"
  | "paid"
  | "void"
  | "uncollectible"
  | (string & {})

export type Invoice = z.infer<typeof invoiceSchema> & {
  status: InvoiceStatus
}

/** Why a line cannot be bought: `already_owned`, `entitlement_required`, `unavailable`, ... */
export const lineRefusalSchema = z.object({
  code: z.string(),
  message: z.string(),
  owned_by: z.string().nullish(),
  hint: z.string().nullish(),
  /** `entitlement_required`: the required keys the customer lacks. */
  missing: z.array(z.string()).optional(),
})
export type LineRefusal = z.infer<typeof lineRefusalSchema>

export const checkoutSessionSchema = invoiceSchema.pick({
  id: true,
  currency: true,
  subtotal: true,
  discount_amount: true,
  discount: true,
  shipping_address: true,
  billing_address: true,
  shipping_option: true,
  shipping_amount: true,
  shipping_provider: true,
  tax_amount: true,
  total: true,
  payment: true,
  payment_options: true,
  pay_url: true,
  embedded: true,
  saved_payment_methods: true,
  success_url: true,
  cancel_url: true,
  created_at: true,
  completed_at: true,
}).extend({
  customer_id: z.string().nullish(),
  origin: z.enum(["customer", "merchant"]),
  status: z.enum(["draft", "open", "complete", "expired"]),
  revision: z.number().int().nonnegative(),
  collect_shipping: z.boolean().optional(),
  shipping_options: z.array(shippingQuotedOptionSchema).optional(),
  shipping_quote_id: z.string().nullish(),
  shipping_quote_expires_at: time.nullish(),
  invoice_id: z.string().nullable(),
  expires_at: time,
  expired_at: time.nullish(),
  lines: z.array(invoiceLineSchema.omit({
    id: true,
    source: true,
    subscription_id: true,
    entitlement_grant_id: true,
  }).extend({ price_id: z.string(), refusal: lineRefusalSchema.nullish() })),
})

/**
 * A purchase whose invoice is issued when checkout completes. A `draft` is
 * the customer's cart: one per customer of a merchant, priced on every read,
 * each line's `refusal` saying why it cannot be bought; creating a checkout
 * session with its `draft_id` and the `revision` read freezes it (`open`),
 * keeping its id.
 */
export type CheckoutSession = z.infer<typeof checkoutSessionSchema>

/** The payment intent the original payment request made. */
export const paymentIntentSchema = z.object({
  id: z.string(),
  invoice_id: z.string().nullish(),
  checkout_session_id: z.string().nullish(),
  customer_id: z.string(),
  status: z.enum(["requires_payment_method", "processing", "requires_action", "succeeded", "failed", "expired", "canceled"]),
  payment_id: z.string().nullish(),
  payment_method_id: z.string().nullish(),
  psp_id: z.string(),
  amount,
  currency: z.string(),
}).refine((pi) => Boolean(pi.invoice_id) !== Boolean(pi.checkout_session_id), {
  message: "A payment intent must identify one bill or checkout session.",
})
export type PaymentIntent = z.infer<typeof paymentIntentSchema>

/** One line priced as a checkout would freeze it, or why it cannot be bought. */
export const previewLineSchema = z.object({
  price_id: z.string(),
  product_id: z.string(),
  description: z.string(),
  quantity: z.number().nullish(),
  unit_amount: amount,
  amount: amount,
  ownership: z.string(),
  billing_interval_hours: z.number().nullish(),
  billing_interval_months: z.number().int().positive().nullish(),
  access_duration_hours: z.number().nullish(),
  refusal: lineRefusalSchema.nullish(),
})
export type PreviewLine = z.infer<typeof previewLineSchema>

export const checkoutPreviewSchema = z.object({
  currency: z.string(),
  subtotal: amount.optional(),
  discount_amount: amount.optional(),
  discount: discountSnapshotSchema.nullish(),
  shipping_amount: amount.optional(),
  tax_amount: amount.optional(),
  total: amount,
  lines: z.array(previewLineSchema),
  payment_options: invoiceSchema.shape.payment_options,
})
export type CheckoutPreview = z.infer<typeof checkoutPreviewSchema>

/**
 * How to pay a checkout or an invoice: a saved card, a card just entered (the token of the
 * PSP's own fields, its `psp_id`), a Solana wallet (`token_symbol`, the
 * token it pays in) or the PSP's hosted page (`return_url`).
 */
export type PaymentInput =
  | { payment_method_id: string }
  | {
      token: string
      psp_id?: string
      billing_details?: NewCard["billing_details"]
    }
  | { token_symbol: string; psp_id?: string }
  | { return_url: string; psp_id?: string }

/** A price's state on one PSP; public routes carry the status only. */
export const productSchema = z.object({
  id: z.string(),
  key: z.string(),
  /** Current mutation counter. */
  revision: z.number().int().nonnegative(),
  display_name: z.string(),
  description: z.string(),
  /** Opaque entitlement keys granted by the product. */
  entitlements: z.array(z.string()),
  /** Keys a customer must already hold to buy the product. */
  required_entitlements: z.array(z.string()).optional(),
  /** Prepaid balance fulfilled once for each qualifying successful payment. */
  credit_grant: z
    .object({
      currency: z.string(),
      amount: amount.nullish(),
      from_payment: z.boolean().optional(),
      unit_price: z
        .object({
          amount,
          currency: z.string(),
        })
        .nullish(),
      expires_after_days: z.number().int().positive().nullish(),
    })
    .nullish(),
  /** Products sharing a group are tiers a subscription can change between. */
  tier_group: z.string().nullable(),
  tier_rank: z.number(),
  archived: z.boolean(),
  prices: z
    .array(priceSchema)
    .nullish()
    .transform((v) => v ?? []),
  created_at: time,
  updated_at: time,
})
export type Product = z.infer<typeof productSchema>

export const paymentSchema = z.object({
  id: z.string(),
  /** `charge | refund | chargeback | dispute_reversal` */
  kind: z.string(),
  /** `succeeded | pending | failed | refunded | partially_refunded` */
  status: z.string(),
  /** Negative for a refund or chargeback. */
  amount: amount,
  amount_refunded: amount.nullish(),
  currency: z.string(),
  subscription_id: z.string().nullish(),
  /** The bill this money movement settles or reverses. */
  invoice_id: z.string().nullish(),
  /** `rail | manual | admin` */
  channel: z.string().nullish(),
  rail: z.string().nullish(),
  created_at: time,
  card: cardSummarySchema.nullish(),
  /** Normalized decline of a failed payment. */
  failure: z
    .object({
      reason: z.string(),
      message: z.string(),
      field: z.string().nullish(),
    })
    .nullish(),
})
export type Payment = z.infer<typeof paymentSchema>

/**
 * An entitlement key the customer holds through a product. `quantity` is the
 * most seats a held per-seat product grants it; null when none is per seat.
 */
export const customerEntitlementSchema: z.ZodType<wire.CustomerEntitlement> =
  z.object({
    customer_id: z.string(),
    entitlement: z.string(),
    quantity: z.number().int().nullable(),
  })
export type CustomerEntitlement = wire.CustomerEntitlement

/**
 * Where the customer stands on one allowance in its current window, in `unit`:
 * major-unit decimal of a named meter's unit or a currency.
 * For a metered entitlement `capacity` is the most a refill leaves it and
 * `remaining` its balance less `held` by open holds; for a rate or spend
 * allowance `used` is what usage took. `remaining` may be negative. A window
 * not yet open, a rate and a lifetime allowance have no `window_starts_at`;
 * `resets_at` is null when nothing refills it.
 */
export const customerAllowanceSchema: z.ZodType<wire.CustomerAllowance> = z.object({
  customer_id: z.string(),
  allowance: z.string(),
  meter: z.string(),
  unit: z.string(),
  capacity: amount,
  used: amount,
  held: amount,
  remaining: amount,
  window_starts_at: time.nullable(),
  resets_at: time.nullable(),
})
export type CustomerAllowance = wire.CustomerAllowance

/** Where the host's page says a checkout's customer came from; each field is optional. */
export type Attribution = Partial<wire.Attribution>

/**
 * What a customer owes in a currency (`amount_due`, never negative) and how
 * its spend is paid (`billing_mode`); null in a merchant's own unit.
 */
export const receivableSchema = z.object({
  billing_mode: z.string(),
  amount_due: amount,
})
export type Receivable = z.infer<typeof receivableSchema>

/**
 * A customer's wallet in one currency or unit, as of `as_of`: `balance` is
 * what its grants hold, and `overdraft_amount` what a unit's usage took
 * beyond them, which its next grant pays ("0" in a currency).
 * `pending_amount` is usage and `accrued_amount` what its running charges
 * have charged that the wallet has not taken yet, all three already taken
 * off `available_amount`; until `depletes_at` (null with no running charge)
 * show `available_amount - accrual_rate_per_hour x hours since as_of`.
 */
export const creditBalanceSchema = z.object({
  currency: z.string(),
  unit: z
    .object({
      code: z.string(),
      name: z.string(),
      symbol: z.string().nullish(),
      scale: z.number().int(),
    })
    .nullish(),
  balance: amount,
  overdraft_amount: amount,
  pending_amount: amount,
  accrued_amount: amount,
  available_amount: amount,
  accrual_rate_per_hour: amount,
  as_of: z.string(),
  depletes_at: z.string().nullable(),
  receivable: receivableSchema.nullable(),
})
export type CreditBalance = z.infer<typeof creditBalanceSchema>

/**
 * The low-balance line a credit balance is judged at: the customer is told once what
 * it may spend is at or under `amount` ("0" is none). `source` is `customer`,
 * `merchant` or `none`.
 */
export const lowBalanceLineSchema = z.object({
  currency: z.string(),
  amount: amount,
  source: z.enum(["customer", "merchant", "none"]),
})
export type LowBalanceLine = z.infer<typeof lowBalanceLineSchema>

/**
 * The signed-in customer's summary (`GET /me`): its credit balance per currency, the
 * default card, and the low-balance line of each balance.
 */
export const accountSchema = z.object({
  id: z.string(),
  credit_balances: z.array(creditBalanceSchema),
  default_payment_method_id: z.string().nullable(),
  low_balance_lines: z.array(lowBalanceLineSchema),
})
export type Account = z.infer<typeof accountSchema>

/**
 * One group of a usage report: its usage items and their total `amount`.
 * Grouped by meter, `key` is the meter, `cell` its matrix cell and
 * `quantity` what it priced, as an exact decimal in the meter's unit:
 * `"0.25"` is a quarter unit.
 */
export const usageRowSchema = z.object({
  key: z.string(),
  cell: z.string().nullish(),
  event_count: z.number(),
  amount,
  quantity: amount.nullish(),
})
export type UsageRow = z.infer<typeof usageRowSchema>

/**
 * One page of the customer's usage in `currency` over the days of `timezone`
 * overlapping [`from`, `to`): its groups by total amount, largest first, then
 * by key, each at the prices usage was taken at. `discount` is what volume
 * tiers took off the window, so the rows less it are what posts.
 * `next_cursor` reads the next page; null on the last.
 */
export const usageSchema = z.object({
  customer_id: z.string(),
  currency: z.string(),
  timezone: z.string(),
  from: time,
  to: time,
  /** `event_type | invoker | meter`; kept open for new values. */
  group_by: z.string(),
  data: z.array(usageRowSchema),
  discount: amount,
  has_more: z.boolean(),
  next_cursor: z
    .string()
    .nullish()
    .transform((v) => v ?? null),
})
export type Usage = z.infer<typeof usageSchema>

/**
 * One bucket of a usage series: its local start, its groups and what volume
 * tiers took off it.
 */
export const usageBucketSchema = z.object({
  starts_at: time,
  rows: z.array(usageRowSchema),
  discount: amount,
})
export type UsageBucket = z.infer<typeof usageBucketSchema>

/**
 * The customer's usage over time: one bucket per `interval` of `timezone`'s
 * calendar from `from` to `to` (the asked window widened to whole buckets),
 * empty ones included. Hours count from each day's first instant, so a day
 * the clocks change has 23 or 25; weeks start Monday.
 */
export const usageSeriesSchema = z.object({
  customer_id: z.string(),
  currency: z.string(),
  /** `hour | day | week | month`; kept open for new values. */
  interval: z.string(),
  timezone: z.string(),
  from: time,
  to: time,
  group_by: z.string(),
  buckets: z.array(usageBucketSchema),
})
export type UsageSeries = z.infer<typeof usageSeriesSchema>

/** Currency code (upper case) to its native-unit scale. */
export type CurrencyScales = Readonly<Record<string, number>>

export const currencySchema = z.object({
  code: z.string(),
  /** Native-unit decimals of every amount on the wire. */
  decimals: z.number(),
  /** Decimals the provider settles in. */
  minor_decimals: z.number().nullish(),
})
export type Currency = z.infer<typeof currencySchema>

export const subscriptionChangePreviewSchema = z.object({
  price_id: z.string(),
  /** Seats of a per-seat price; null otherwise. */
  quantity: z.number().nullish(),
  rail: z.string().nullish(),
  currency: z.string(),
  /** Charged immediately; `"0"` for a change at period end. */
  amount_due_now: amount,
  /** The new price, charged at the next renewal. */
  next_charge_amount: amount,
  next_charge_date: time.nullish(),
  /** `now | period_end` */
  effective: z.string(),
  /** The rail finalizes the exact amount (Stripe provider changes). */
  is_estimate: z.boolean().nullish(),
  message: z.string().nullish(),
})
export type SubscriptionChangePreview = z.infer<
  typeof subscriptionChangePreviewSchema
>

/** A price the subscription can change to now, with the change's preview. */
export const subscriptionChangeOptionSchema = z.object({
  product: subscriptionProductSchema,
  price: fixedPriceSchema,
  preview: subscriptionChangePreviewSchema,
})
export type SubscriptionChangeOption = z.infer<
  typeof subscriptionChangeOptionSchema
>

export const subscriptionChangeSchema = z.object({
  /** `succeeded | processing | requires_action | blocked` */
  status: z.string(),
  /** `now | period_end` */
  effective: z.string().nullish(),
  price_id: z.string().nullish(),
  quantity: z.number().nullish(),
  /** The subscription now carrying the plan (an upgrade may open a successor). */
  subscription_id: z.string().nullish(),
  /** On `requires_action`: complete it, then `confirmSubscriptionChange`. */
  next_action: nextActionSchema.nullish(),
  /** When a change at period end takes effect. */
  delayed_start: time.nullish(),
  currency: z.string().nullish(),
  amount_due_now: amount.nullish(),
  next_charge_amount: amount.nullish(),
  next_charge_date: time.nullish(),
  message: z.string().nullish(),
})
export type SubscriptionChange = z.infer<typeof subscriptionChangeSchema>

/**
 * The merchant's browser payment setup: its armed PSPs with their public
 * values and, with a Solana PSP, the network and accepted tokens a wallet
 * adapter is configured with.
 */
export const paymentConfigSchema = z.object({
  psps: z
    .array(pspConfigSchema)
    .nullish()
    .transform((v) => v ?? []),
  /**
   * The billing details a new card's form asks for: `auto` asks for the
   * postal code, and requires it, only in the US.
   */
  billing_fields: z
    .object({
      country: z.enum(["required", "optional", "hidden"]).catch("required"),
      postal_code: z
        .enum(["auto", "required", "optional", "hidden"])
        .catch("auto"),
    })
    .nullish()
    .transform(
      (v) => v ?? { country: "required" as const, postal_code: "auto" as const }
    ),
  solana: z
    .object({
      /** `mainnet | devnet | testnet` */
      network: z.string(),
      /** `solana:<network>` */
      chain: z.string(),
      preferred_token: z.string().nullish(),
      tokens: z
        .array(
          z.object({
            symbol: z.string(),
            name: z.string().nullish(),
            mint: z.string(),
            decimals: z.number().int(),
            preferred: z.boolean().nullish(),
            recurring_eligible: z.boolean().nullish(),
          })
        )
        .nullish()
        .transform((v) => v ?? []),
    })
    .nullish(),
})
export type PaymentConfig = z.infer<typeof paymentConfigSchema>

/**
 * The challenge to solve when a request answers 403 `captcha_required`: load
 * `script_url`, solve with `site_key` and `action`, and resend the request
 * with the token in the `token_header` header.
 */
export const captchaConfigSchema = z.object({
  provider: z.string(),
  site_key: z.string(),
  script_url: z.string(),
  action: z.string(),
  token_header: z.string(),
})
export type CaptchaConfig = z.infer<typeof captchaConfigSchema>

/** The merchant as its customers see it; logo and support are https. */
export const publicMerchantSchema = z.object({
  display_name: z.string(),
  logo_url: z.string().nullish(),
  support_url: z.string().nullish(),
  terms_url: z.string().nullish(),
  privacy_url: z.string().nullish(),
  /** The name card charges carry on statements. */
  statement_descriptor: z.string().nullish(),
  /** The origins that may frame its embedded payment pages. */
  embed_origins: z
    .array(z.string())
    .nullish()
    .transform((v) => v ?? []),
})
export type PublicMerchant = z.infer<typeof publicMerchantSchema>

/**
 * What any browser needs to know about the deployment (`GET /config`, no
 * credential): the mount's capabilities, the currency registry, the captcha
 * (null when the deployment challenges nobody) and whether it serves usage
 * (an event store is attached).
 */
export const publicConfigSchema = z.object({
  capabilities: z.object({
    route_groups: z.record(z.string(), z.boolean()),
    features: z.record(z.string(), z.boolean()),
  }),
  currencies: z
    .array(currencySchema)
    .nullish()
    .transform((v) => v ?? []),
  captcha: captchaConfigSchema.nullish(),
  usage: z
    .boolean()
    .nullish()
    .transform((v) => v ?? true),
})
export type PublicConfig = z.infer<typeof publicConfigSchema>

/**
 * What a customer's browser needs to know about the merchant it pays
 * (`GET /me/config`): its payment setup and how it presents itself.
 */
export const customerConfigSchema = z.object({
  payment: paymentConfigSchema,
  merchant: publicMerchantSchema,
  /** The customer's country as the merchant's proxy reports it, or "". */
  client_country: z
    .string()
    .nullish()
    .transform((v) => v ?? ""),
  /** The merchant's own pricing units (credits, tokens, an in-game currency) and their scales. */
  pricing_units: z
    .array(
      z.object({
        code: z.string(),
        name: z.string(),
        symbol: z.string().nullish(),
        scale: z.number().int(),
      })
    )
    .nullish()
    .transform((v) => v ?? []),
})
export type CustomerConfig = z.infer<typeof customerConfigSchema>

/**
 * What a card setup hands the server: tokenized data only, never a PAN.
 * OpenRails reads the saved card's brand, last four and expiry from the PSP.
 */
interface NewCardFields {
  /** The PSP the card is saved with (`psp_id` of a rail option); required. */
  psp_id: string
  billing_details?: {
    name?: string
    email?: string
    address?: { postal_code?: string; country?: string }
  }
}

/**
 * A card to save: the single-use token of the PSP's own fields (a Collect.js
 * token, a Stripe `pm_`), or, for a PSP whose `card_entry` is `server`
 * (`flow: "card"`), the card itself, posted to OpenRails and never
 * kept by this package. A HyperSwitch capture starts without either; reuse an
 * Idempotency-Key and confirm the pending method with its vendor session token.
 */
export type NewCard = NewCardFields &
  (
    | { token: string; card?: never }
    | { card: CardEntry; token?: never }
    | { token?: never; card?: never }
  )

/** A token issued by the vendor session of an owned pending payment method. */
export interface CardCaptureReference {
  card_vault_id: string
  session_id: string
  token: string
}

/** A subscription summary embedded on a recurring charge mandate. */
export const mandateSubscriptionSchema: z.ZodType<wire.MandateSubscription> =
  z.object({
    id: z.string(),
    product: z.string(),
    amount,
    billing_interval_hours: z.number().int().nullable(),
    billing_interval_months: z.number().int().nullable(),
    next_charge_at: time.nullable(),
  })
export type MandateSubscription = wire.MandateSubscription

/** A live customer charge mandate (`GET /me/mandates`). */
export const mandateSchema = z.object({
  id: z.string(),
  kind: z.enum(["card_on_file", "recurring", "unscheduled"]),
  status: z.enum(["active", "ended", "requires_reconsent", "revoked"]),
  currency: z.string().nullable(),
  payment_method_id: z.string().nullable(),
  card: cardSummarySchema.nullable(),
  subscription: mandateSubscriptionSchema.nullable(),
  accepted_at: time.nullable(),
  ended_at: time.nullable(),
})
export type Mandate = z.infer<typeof mandateSchema>

/** Result of revoking a customer charge mandate (`POST /me/mandates/{id}/revoke`). */
export const mandateRevocationSchema = z.object({
  mandate: mandateSchema,
  subscription: subscriptionSchema.nullable(),
  usage_invoices: z
    .array(invoiceSchema)
    .nullish()
    .transform((v) => v ?? []),
})
export type MandateRevocation = z.infer<typeof mandateRevocationSchema>

/** Result of retrying a past-due subscription now (`POST /me/subscriptions/{id}/retry-now`). */
export const subscriptionRetryNowResultSchema = z.object({
  subscription: subscriptionSchema,
  status: z.string(),
  replayed: z.boolean(),
})
export type SubscriptionRetryNowResult = z.infer<
  typeof subscriptionRetryNowResultSchema
>

/** One ledger entry on a customer credit balance (`GET /me/credit-transactions`). */
export const creditTransactionSchema: z.ZodType<wire.CreditTransaction> =
  z.object({
    id: z.string(),
    customer_id: z.string(),
    currency: z.string(),
    type: z.enum(["deposit", "expire", "refund", "spend"]),
    amount,
    ending_balance: amount,
    credit_grant_id: z.string(),
    invoker: z.string().nullable(),
    resource: z.string().nullable(),
    source: z.string(),
    source_id: z.string(),
    invoice_id: z.string().nullable(),
    created_at: time,
  })
export type CreditTransaction = wire.CreditTransaction

/** Elapsed access in whole seconds per requested entitlement (`GET /me/access-tenure`). */
export const accessTenureSchema: z.ZodType<wire.AccessTenure> = z.object({
  as_of: time,
  seconds: z.record(z.string(), z.number().int()).nullable(),
})
export type AccessTenure = wire.AccessTenure

/** Stripe Customer Portal redirect target (`POST /me/stripe/billing-portal-sessions`). */
export const stripePortalSessionSchema: z.ZodType<wire.StripePortalSession> =
  z.object({
    url: z.string(),
  })
export type StripePortalSession = wire.StripePortalSession

/** One active buyer-facing fixed price in a merchant's public pricing table. */
export const publicPricingPriceSchema = z.object({
  id: z.string(),
  key: z.string(),
  billing_type: z.enum(["one_time", "recurring"]),
  amount,
  currency: z.string(),
  customer_amount: z
    .object({ min_amount: amount, max_amount: amount })
    .nullish(),
  quantity: z
    .object({
      min: z.number().int().positive(),
      max: z.number().int().positive(),
    })
    .nullish(),
  access_duration_hours: z.number().int().nullish(),
  billing_interval_hours: z.number().int().nullish(),
  billing_interval_months: z.number().int().positive().nullish(),
})
export type PublicPricingPrice = z.infer<typeof publicPricingPriceSchema>

/** One active non-archived product in a merchant's public pricing table. */
export const publicPricingProductSchema = z.object({
  id: z.string(),
  key: z.string(),
  display_name: z.string(),
  description: z.string().nullish(),
  tier_group: z.string().nullish(),
  tier_rank: z.number().int(),
  entitlements: z
    .array(z.string())
    .nullish()
    .transform((v) => v ?? []),
  credit_grant: z
    .object({
      currency: z.string(),
      amount: amount.nullish(),
      from_payment: z.boolean().optional(),
      unit_price: z
        .object({
          amount,
          currency: z.string(),
        })
        .nullish(),
      expires_after_days: z.number().int().positive().nullish(),
    })
    .nullish(),
  prices: z
    .array(publicPricingPriceSchema)
    .nullish()
    .transform((v) => v ?? []),
})
export type PublicPricingProduct = z.infer<typeof publicPricingProductSchema>

/** Unauthenticated buyer-facing catalog for one active merchant (`GET /merchants/{slug}/pricing`). */
export const publicPricingTableSchema = z.object({
  merchant_slug: z.string(),
  merchant_name: z.string(),
  products: z
    .array(publicPricingProductSchema)
    .nullish()
    .transform((v) => v ?? []),
})
export type PublicPricingTable = z.infer<typeof publicPricingTableSchema>

/** Where the customer's payment UI rendered. */
export type PortalFailureSurface = NonNullable<
  wire.ReportPortalFailureParams["surface"]
>
/** Which client-side payment component failed. */
export type PortalFailureDriver = NonNullable<
  wire.ReportPortalFailureParams["driver"]
>
/** Closed-enum reason for a client-side portal failure. */
export type PortalFailureReason = NonNullable<
  wire.ReportPortalFailureParams["reason"]
>
/** Structured client-side portal failure report (`POST /me/portal-failures`). */
export interface ReportPortalFailureParams {
  payable_id?: string
  psp_id?: string
  surface: PortalFailureSurface
  driver: PortalFailureDriver
  reason: PortalFailureReason
}
