// Types mirror the Go handlers' JSON shapes exactly (see internal/http/handlers).
// Money is native units at the currency registry scale; exact wires send int64
// decimal strings (docs/client.md#without-the-go-client).

import type { Subscription } from "#orck/client/generated/wire"

export type SubscriptionStatus =
  | "pending"
  | "active"
  | "past_due"
  | "awaiting_method"
  | "unverified"
  | "canceled"
export type Rail = "nmi" | "ccbill" | "solana" | "stripe" | string

// --- Shared Client DTOs (subscription and profile endpoints) ---

// A customer's keys are the keys of the products they hold; quantity is the
// most seats a held per-seat product grants (null: none per seat).
export interface CustomerEntitlement {
  customer_id: string
  entitlement: string
  quantity: number | null
}

export interface RawProductAccessGrant {
  id: string
  customer_id?: string
  product_id: string
  product_key: string
  product_name: string
  source_type: string
  source_id: string
  payment_id?: string | null
  grant_reason?: string | null
  granted_by?: string | null
  note?: string | null
  status: string
  // null: an imported grant whose source recorded no start.
  starts_at: string | null
  ends_at?: string | null
  revoked_at?: string | null
  revoke_reason?: string | null
}

export interface Page<T> {
  data: T[]
  next_cursor: string | null
}

// --- Subscription admin response (list/detail) ---

// AdminSubscription is a subscription as the merchant routes serve it.
export type AdminSubscription = Subscription

export type {
  ChangeSubscriptionParams,
  SubscriptionChange,
  SubscriptionChangePreview,
} from "#orck/client/generated/wire"

// --- Catalog ---

export type UsageAggregation =
  "sum" | "count" | "max" | "min" | "unique_count" | "latest"
export type UsagePriceModel = "per_unit" | "tiered" | "package"

// PSPRoutingSkip mirrors the routing skip vocabulary
// (internal/db/models/invoice_attempt.go). null = the PSP is eligible.
export type PSPRoutingSkip =
  | "unknown_selector"
  | "ambiguous_selector"
  | "not_armed"
  | "credentials_missing"
  | "link_missing"
  | "not_sold_via"
  | "not_a_charge_psp"
  | "provider_price"
  | "mode_unsupported"
  | "posture_disarmed"
  | "service_unavailable"
  | "resolve_failed"

export interface PSPRoutingCandidate {
  psp: string
  rail: Rail
  skip: PSPRoutingSkip | null
}

// PSPRoutingPreview is POST /merchant/psps/routing-preview (or#288): which
// PSP a purchase for this price would use, and why every other PSP was passed
// over. Read-only — it creates nothing.
export interface PSPRoutingPreview {
  policy: string
  rule: number | null
  psp: string | null
  rail: Rail | null
  mode: string | null
  candidates: PSPRoutingCandidate[]
}

// --- Price migrations ---

export type {
  PriceMigration,
  PriceMigrationCancel,
  PriceMigrationPreview,
  ScheduledChange,
} from "#orck/client/generated/wire"

// --- Ops ---

// The findings queue at a glance, from the metrics query's findings measures.
export interface FindingsGauges {
  total_open: number
  orphaned_members: number
  freeloaders: number
  duplicate_coverage: number
}

// --- Settings / providers ---

export type {
  AlertWebhook,
  MerchantConfigurationState,
  PSP,
  RailDefinition,
} from "#orck/client/generated/wire"

// --- Alerting (#736) ---

export type AlertSeverity = "warning" | "critical"
