// Types mirror the Go handlers' JSON shapes exactly (see internal/http/handlers).
// Money is an exact major-unit decimal string at the currency registry scale
// (docs/client.md#without-the-go-client).

import type { Subscription } from "#orck/wire"

export type SubscriptionStatus = Subscription["status"]
export type SubscriptionDunningState = Subscription["dunning_state"]
export type SubscriptionEndReason = Subscription["end_reason"]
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
  starts_at: string
  ends_at?: string | null
  revoked_at?: string | null
  revoke_reason?: string | null
}

// --- Subscription admin response (list/detail) ---

// AdminSubscription is a subscription as the merchant routes serve it.
export type AdminSubscription = Subscription

export type {
  ChangeSubscriptionParams,
  SubscriptionChange,
  SubscriptionChangePreview,
} from "#orck/wire"

export interface CausalExplanationNode {
  node: string
  kind: string
  summary: string
  eval_count: number
  parents?: CausalExplanationNode[]
}

export interface SubscriptionExplanationDesiredIntent {
  kind: string
  idempotency_key: string
  due_at?: string | null
  reason?: string
}

export interface SubscriptionExplanation {
  subscription_id: string
  evaluated_at: string
  stored_status: SubscriptionStatus
  derived_status: SubscriptionStatus
  dunning_state?: SubscriptionDunningState | null
  unverified_risk: boolean
  in_sync: boolean
  invariant_error?: string
  desired_intents: SubscriptionExplanationDesiredIntent[]
  explanation: CausalExplanationNode
  formatted_tree: string
}

// --- Catalog ---

// PSPRoutingSkip mirrors the routing skip vocabulary
// (internal/db/models/collection.go). null = the PSP is eligible.
export type PSPRoutingSkip =
  | "unknown_selector"
  | "ambiguous_selector"
  | "not_armed"
  | "credentials_missing"
  | "link_missing"
  | "not_sold_via"
  | "not_taking_new_payments"
  | "provider_price"
  | "mode_unsupported"
  | "currency_unsupported"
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
} from "#orck/wire"

// --- Ops ---

// The open incidents at a glance, from the metrics query's open_incidents.
export interface IncidentGauges {
  total_open: number
  orphaned_members: number
  freeloaders: number
  duplicate_coverage: number
}

// --- Settings / providers ---

export type {
  MerchantConfigurationState,
  PSP,
  RailDefinition,
} from "#orck/wire"
