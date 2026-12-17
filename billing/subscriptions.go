package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// SubscriptionStatus is a subscription's top-level lifecycle state.
type SubscriptionStatus string

const (
	SubscriptionActive  SubscriptionStatus = "active"
	SubscriptionPastDue SubscriptionStatus = "past_due"
	SubscriptionEnded   SubscriptionStatus = "ended"
)

// SubscriptionStatuses is every SubscriptionStatus.
func SubscriptionStatuses() []SubscriptionStatus {
	return []SubscriptionStatus{SubscriptionActive, SubscriptionPastDue, SubscriptionEnded}
}

// DunningState is the recovery phase of a past_due subscription. Null unless
// Status is past_due.
type DunningState string

const (
	DunningStateRetrying       DunningState = "retrying"
	DunningStateAwaitingMethod DunningState = "awaiting_method"
	DunningStateResumedBacklog DunningState = "resumed_backlog"
	DunningStateIssuerDeferred DunningState = "issuer_deferred"
)

// DunningStates is every DunningState.
func DunningStates() []DunningState {
	return []DunningState{
		DunningStateRetrying,
		DunningStateAwaitingMethod,
		DunningStateResumedBacklog,
		DunningStateIssuerDeferred,
	}
}

// EndReason is why an ended or cancel_at_period_end subscription ends. Null
// otherwise.
type EndReason string

const (
	// EndReasonUser: the customer canceled.
	EndReasonUser EndReason = "user"
	// EndReasonMerchant: the merchant canceled it.
	EndReasonMerchant EndReason = "merchant"
	// EndReasonDunningExhausted: a payment failed and dunning exhausted without recovery.
	EndReasonDunningExhausted EndReason = "dunning_exhausted"
	// EndReasonUnpaidCutoff: ended at the unpaid cutoff without recovery.
	EndReasonUnpaidCutoff EndReason = "unpaid_cutoff"
	// EndReasonProviderEnded: its provider confirmed it ended without a more specific reason.
	EndReasonProviderEnded EndReason = "provider_ended"
	// EndReasonChargeback: a chargeback ended it.
	EndReasonChargeback EndReason = "chargeback"
	// EndReasonRefund: a refund ended it.
	EndReasonRefund EndReason = "refund"
	// EndReasonUpgrade: a tier upgrade superseded it.
	EndReasonUpgrade EndReason = "upgrade"
	// EndReasonAbandoned: its first payment never completed.
	EndReasonAbandoned EndReason = "abandoned"
	// EndReasonUnknown: its source recorded the end, not why.
	EndReasonUnknown EndReason = "unknown"
)

// EndReasons is every EndReason.
func EndReasons() []EndReason {
	return []EndReason{
		EndReasonUser,
		EndReasonMerchant,
		EndReasonDunningExhausted,
		EndReasonUnpaidCutoff,
		EndReasonProviderEnded,
		EndReasonChargeback,
		EndReasonRefund,
		EndReasonUpgrade,
		EndReasonAbandoned,
		EndReasonUnknown,
	}
}

// SubscriptionSort orders a subscription list. Each order has one direction;
// ordered by a time a subscription may lack, the list holds only those with it.
type SubscriptionSort string

const (
	// SubscriptionSortCreatedAt is the newest first, the default.
	SubscriptionSortCreatedAt SubscriptionSort = "created_at"
	// SubscriptionSortCurrentPeriodEndsAt is the soonest period end first.
	SubscriptionSortCurrentPeriodEndsAt SubscriptionSort = "current_period_ends_at"
	// SubscriptionSortCanceledAt is the latest cancellation first.
	SubscriptionSortCanceledAt SubscriptionSort = "canceled_at"
	// SubscriptionSortStartedAt is the latest start first; a start no source
	// recorded sorts at its earliest evidence.
	SubscriptionSortStartedAt SubscriptionSort = "started_at"
)

// SubscriptionSorts is every SubscriptionSort.
func SubscriptionSorts() []SubscriptionSort {
	return []SubscriptionSort{SubscriptionSortCreatedAt, SubscriptionSortCurrentPeriodEndsAt, SubscriptionSortCanceledAt, SubscriptionSortStartedAt}
}

// SubscriptionListView selects a named staff subscription filter.
type SubscriptionListView string

const (
	// SubscriptionViewRenewingSoon selects active, renewing subscriptions whose
	// period ends between the start of today and the start of seven days from
	// today, inclusive in UTC. Its default sort is current_period_ends_at.
	SubscriptionViewRenewingSoon SubscriptionListView = "renewing_soon"
	// SubscriptionViewAwaitingMethod selects past-due subscriptions waiting
	// for a new payment method.
	SubscriptionViewAwaitingMethod SubscriptionListView = "awaiting_method"
)

// SubscriptionListParams filters one page of the merchant's subscriptions,
// in Sort's order (newest first by default).
type SubscriptionListParams struct {
	PageRequest
	// IDs instead reads 1 to MaxBatchItems named subscriptions in one page,
	// whatever their state; unknown ones are absent.
	IDs          []SubscriptionID   `form:"ids,comma"`
	CustomerID   CustomerID         `form:"customer_id"`
	Status       SubscriptionStatus `form:"status"`
	DunningState DunningState       `form:"dunning_state"`
	EndReason    EndReason          `form:"end_reason"`
	// CancelAtPeriodEnd keeps subscriptions scheduled to cancel at the end of
	// their current period (true) or not (false).
	CancelAtPeriodEnd *bool     `form:"cancel_at_period_end"`
	ProductID         ProductID `form:"product_id"`
	// Dunning keeps the subscriptions in dunning: past_due or
	// awaiting_method, each with its Dunning.
	Dunning bool                 `form:"dunning"`
	Rail    Rail                 `form:"rail"`
	PriceID PriceID              `form:"price_id"`
	Sort    SubscriptionSort     `form:"sort"`
	View    SubscriptionListView `form:"view"`
	// CreatedAfter through ExpiresBefore bound the instants they name; zero
	// bounds nothing.
	CreatedAfter  time.Time `form:"created_after"`
	CreatedBefore time.Time `form:"created_before"`
	// StartedAfter and StartedBefore keep the subscriptions whose recorded
	// start lies between them; one no source recorded a start for is left out.
	StartedAfter   time.Time `form:"started_after"`
	StartedBefore  time.Time `form:"started_before"`
	CanceledAfter  time.Time `form:"canceled_after"`
	CanceledBefore time.Time `form:"canceled_before"`
	ExpiresBefore  time.Time `form:"expires_before"`
	// ScheduledChangeBefore keeps the subscriptions whose MRR is scheduled to
	// change by then: a cancellation at period end, or a scheduled price or
	// seat change, effective at or before it.
	ScheduledChangeBefore time.Time `form:"scheduled_change_before"`
	// AtRisk keeps the subscriptions whose MRR is at risk; RiskReason keeps
	// those at risk for that reason.
	AtRisk     bool          `form:"at_risk"`
	RiskReason MRRRiskReason `form:"risk_reason"`
}

// CollectionPolicy is read-only scheduling and recovery ownership for a
// subscription.
type CollectionPolicy string

const (
	// CollectionPolicyProvider: the provider charges and retries.
	CollectionPolicyProvider CollectionPolicy = "provider"
	// CollectionPolicyNMISchedule: NMI charges on its schedule and OpenRails
	// recovers past-due renewals.
	CollectionPolicyNMISchedule CollectionPolicy = "nmi_schedule"
	// CollectionPolicyEngine: OpenRails charges and retries.
	CollectionPolicyEngine CollectionPolicy = "engine"
)

// CancelMode classifies how subscriber-facing cancellation behaves for a
// subscription.
type CancelMode string

const (
	// CancelModeReversible: cancellation can be undone before the paid period ends.
	CancelModeReversible CancelMode = "reversible"
	// CancelModeDestructive: cancellation tears down the rail-side subscription.
	CancelModeDestructive CancelMode = "destructive"
	// CancelModeExternalPortal: the subscriber cancels or resumes on the rail's own site.
	CancelModeExternalPortal CancelMode = "external_portal"
)

// Subscription is one subscription's lifecycle and recovery state. The
// merchant routes and the customer's /v1/me/subscriptions routes serve this
// one shape; the self routes also fill ScheduledChange's Price and Product,
// CancelPortalURL and Access.
type Subscription struct {
	// CollectionPolicy is read-only scheduling/recovery ownership.
	CollectionPolicy CollectionPolicy `json:"collection_policy"`
	// ConsolidateWithUsage attaches aligned engine subscription renewals onto
	// the customer's period usage invoice instead of issuing a standalone bill.
	ConsolidateWithUsage bool             `json:"consolidate_with_usage"`
	Recovery             *PaymentRecovery `json:"recovery,omitempty"`
	// Dunning is the declined renewal being collected; null unless the
	// subscription is past_due or awaiting_method.
	Dunning    *SubscriptionDunning `json:"dunning"`
	ID         SubscriptionID       `json:"id"`
	CustomerID CustomerID           `json:"customer_id"`
	// CustomerContact is the customer's directory contact on a staff list;
	// null when the directory holds none or could not answer.
	CustomerContact *CustomerContact `json:"customer_contact"`
	ProductID       ProductID        `json:"product_id"`
	// PriceID is what it bills; null on a provider-run subscription whose
	// price its source did not record (it adds no MRR until it is known).
	PriceID *PriceID `json:"price_id"`
	// Quantity is the seats of a per-seat price: each period bills the unit
	// amount times Quantity. Null unless the price is sold per seat.
	Quantity *int `json:"quantity"`
	// Items are the live recurring items billed together on this subscription
	// (the primary item at position 0 plus any add-on items).
	Items []SubscriptionItem `json:"items,omitempty"`
	// MRR is what the subscription adds to monthly recurring revenue, with
	// its scheduled change; the merchant routes fill it, the customer's own
	// routes leave it null.
	MRR *SubscriptionMRR `json:"mrr"`
	// MRRRisk is why the subscription's MRR is at risk, or null; the
	// merchant routes fill it.
	MRRRisk *MRRRisk `json:"mrr_risk"`
	// ProviderSchedule is the read-time view of the mirrored provider schedule
	// and its derived sync standing; merchant routes fill it for provider-backed
	// subscriptions, while customer self routes and engine-only subscriptions
	// leave it omitted.
	ProviderSchedule   *SubscriptionProviderSchedule `json:"provider_schedule,omitempty"`
	PSPID              PSPID                         `json:"psp_id"`
	Rail               Rail                          `json:"rail"`
	RailSubscriptionID *string                       `json:"rail_subscription_id"`
	Status             SubscriptionStatus            `json:"status"`
	DunningState       *DunningState                 `json:"dunning_state"`
	// CancelAtPeriodEnd is true when the subscription is scheduled to cancel at
	// CurrentPeriodEndsAt while remaining active until then.
	CancelAtPeriodEnd bool `json:"cancel_at_period_end"`
	// Terms are what it bills each cycle; null while neither its provider nor
	// its price states them.
	Terms *SubscriptionTerms `json:"terms"`
	// ScheduledChange is the change waiting for the next renewal, or null.
	ScheduledChange *ScheduledChange `json:"scheduled_change"`
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	// MandateID is the agreement the subscription renews under; null when it
	// has none (a provider-owned subscription, or one waiting for a card).
	MandateID *MandateID `json:"mandate_id"`
	// StartedAt is null when its source recorded no start.
	StartedAt             *time.Time      `json:"started_at"`
	EndedAt               *time.Time      `json:"ended_at"`
	CurrentPeriodStartsAt *time.Time      `json:"current_period_starts_at"`
	CurrentPeriodEndsAt   *time.Time      `json:"current_period_ends_at"`
	CanceledAt            *time.Time      `json:"canceled_at"`
	EndReason             *EndReason      `json:"end_reason"`
	Resumable             bool            `json:"resumable"`
	CancelMode            CancelMode      `json:"cancel_mode"`
	Price                 *Price          `json:"price,omitempty"`
	Product               *ProductSummary `json:"product,omitempty"`
	// Card is display data for the card the subscription charges: its own
	// (PaymentMethodID), or, when PaymentMethodID is null on a card
	// subscription, the customer's default card.
	Card *CardDetails `json:"card,omitempty"`
	// CancelPortalURL is where the customer cancels when CancelMode is
	// external_portal (rails that keep cancellation on their own site).
	CancelPortalURL *string `json:"cancel_portal_url,omitempty"`
	// CanCancel reports whether the customer can request a stop through OpenRails.
	// The self routes fill it.
	CanCancel *bool `json:"can_cancel,omitempty"`
	// Access summarizes the paid access this subscription grants; the self
	// routes fill it.
	Access *SubscriptionAccess `json:"access,omitempty"`
	// NextAction is set only on the answer to an action that asks for the
	// customer's own step (a Solana cancel's optional on-chain cancel, signed
	// by the customer's wallet). Complete the step and repeat the request with
	// its result.
	NextAction *NextAction `json:"next_action"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// UpdateSubscriptionParams updates mutable engine-owned subscription settings.
type UpdateSubscriptionParams struct {
	// ConsolidateWithUsage attaches aligned renewals onto the customer's period
	// usage invoice. Only allowed on engine-owned subscriptions.
	ConsolidateWithUsage *bool `json:"consolidate_with_usage,omitempty"`
}

// MaxSubscriptionItems is the maximum number of live recurring items a single
// subscription may hold (its primary item plus add-ons).
const MaxSubscriptionItems = 25

// SubscriptionItem is one recurring item billed on a subscription (its primary
// plan at position 0 or an add-on item).
type SubscriptionItem struct {
	ID        SubscriptionItemID `json:"id"`
	Position  int                `json:"position"`
	IsPrimary bool               `json:"is_primary"`
	ProductID ProductID          `json:"product_id"`
	// PriceID is what this item bills; null only on a primary item of a
	// provider-run subscription whose source did not record the price.
	PriceID *PriceID `json:"price_id"`
	// Quantity is the seats of a per-seat price; null unless sold per seat.
	Quantity *int `json:"quantity"`
	// RailItemID is the provider subscription item identifier on provider-owned
	// Stripe subscriptions; null otherwise.
	RailItemID *string `json:"rail_item_id,omitempty"`
	// ScheduledChange is the item-level change waiting for the next renewal, or
	// null when none is scheduled.
	ScheduledChange *ScheduledItemChange `json:"scheduled_change,omitempty"`
	Price           *Price               `json:"price,omitempty"`
	Product         *ProductSummary      `json:"product,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// ScheduledItemChange is a change waiting for the next renewal on one
// subscription item: a price change, a seat-count change, or a scheduled
// removal (Remove == true, non-primary items only).
type ScheduledItemChange struct {
	PriceID     *PriceID        `json:"price_id,omitempty"`
	Quantity    *int            `json:"quantity,omitempty"`
	Remove      bool            `json:"remove,omitempty"`
	EffectiveAt time.Time       `json:"effective_at"`
	CreatedAt   time.Time       `json:"created_at"`
	Price       *Price          `json:"price,omitempty"`
	Product     *ProductSummary `json:"product,omitempty"`
}

// AddSubscriptionItemParams adds a recurring add-on item to an active engine
// subscription. ProrationBehavior defaults to "create_prorations" (customer
// prorated charge now); merchant staff may pass "none" to add the item now
// with $0 charged until the next renewal.
type AddSubscriptionItemParams struct {
	PriceID           PriceID `json:"price_id"`
	Quantity          *int    `json:"quantity,omitempty"`
	ProrationBehavior string  `json:"proration_behavior,omitempty"`
	Reason            string  `json:"reason,omitempty"`
}

// UpdateSubscriptionItemParams updates a live subscription item's price,
// quantity, or scheduled change. Effective is "now" or "period_end" (defaults
// to "now" for customer increases/upgrades and "period_end" for decreases,
// downgrades, and staff changes unless ProrationBehavior is "none").
type UpdateSubscriptionItemParams struct {
	PriceID               *PriceID `json:"price_id,omitempty"`
	Quantity              *int     `json:"quantity,omitempty"`
	Effective             string   `json:"effective,omitempty"`
	ProrationBehavior     string   `json:"proration_behavior,omitempty"`
	CancelScheduledChange bool     `json:"cancel_scheduled_change,omitempty"`
	Reason                string   `json:"reason,omitempty"`
}

// RemoveSubscriptionItemParams removes a non-primary subscription item.
// Effective defaults to "period_end"; staff may pass "now" (and optionally
// RevokeAccess) to remove immediately without a cash refund.
type RemoveSubscriptionItemParams struct {
	Effective    string `form:"effective" json:"effective,omitempty"`
	RevokeAccess bool   `form:"revoke_access" json:"revoke_access,omitempty"`
	Reason       string `form:"reason" json:"reason,omitempty"`
}

// PreviewSubscriptionItemChangeParams dry-runs an add, update, or remove
// mutation without writing to the database.
type PreviewSubscriptionItemChangeParams struct {
	Action            string              `json:"action"`
	ItemID            *SubscriptionItemID `json:"item_id,omitempty"`
	PriceID           *PriceID            `json:"price_id,omitempty"`
	Quantity          *int                `json:"quantity,omitempty"`
	Effective         string              `json:"effective,omitempty"`
	ProrationBehavior string              `json:"proration_behavior,omitempty"`
}

// SubscriptionItemChange is the result of adding, updating, or removing a
// subscription item.
type SubscriptionItemChange struct {
	Status           string              `json:"status"`
	Effective        string              `json:"effective"`
	SubscriptionID   SubscriptionID      `json:"subscription_id"`
	ItemID           *SubscriptionItemID `json:"item_id,omitempty"`
	Item             *SubscriptionItem   `json:"item,omitempty"`
	Rail             Rail                `json:"rail"`
	NextAction       *NextAction         `json:"next_action,omitempty"`
	TransactionID    *string             `json:"transaction_id,omitempty"`
	Currency         catalog.Currency    `json:"currency"`
	AmountDueNow     catalog.Decimal     `json:"amount_due_now"`
	TaxAmount        catalog.Decimal     `json:"tax_amount,omitempty"`
	NextChargeAmount catalog.Decimal     `json:"next_charge_amount"`
	NextChargeDate   *time.Time          `json:"next_charge_date,omitempty"`
	Message          string              `json:"message,omitempty"`
}

// SubscriptionItemChangePreview is the read-only quote for a subscription item
// add, update, or remove operation.
type SubscriptionItemChangePreview struct {
	Effective        string              `json:"effective"`
	ItemID           *SubscriptionItemID `json:"item_id,omitempty"`
	PriceID          *PriceID            `json:"price_id,omitempty"`
	Quantity         *int                `json:"quantity,omitempty"`
	Rail             Rail                `json:"rail"`
	Currency         catalog.Currency    `json:"currency"`
	AmountDueNow     catalog.Decimal     `json:"amount_due_now"`
	TaxAmount        catalog.Decimal     `json:"tax_amount,omitempty"`
	NextChargeAmount catalog.Decimal     `json:"next_charge_amount"`
	NextChargeDate   *time.Time          `json:"next_charge_date,omitempty"`
	Message          string              `json:"message,omitempty"`
}

// SubscriptionTerms are what a subscription bills each cycle for all its
// seats: the terms its provider states (a read of the provider records them),
// else its price's. Exactly one interval is set. MonthlyAmount is Amount over
// a month, as MRR counts it: per calendar month, a week 52/12 to a month,
// other hours 730.485 to a month.
type SubscriptionTerms struct {
	Amount         catalog.Decimal         `json:"amount"`
	Currency       catalog.Currency        `json:"currency"`
	IntervalMonths *int                    `json:"interval_months"`
	IntervalHours  *int                    `json:"interval_hours"`
	MonthlyAmount  catalog.Decimal         `json:"monthly_amount"`
	Source         SubscriptionTermsSource `json:"source"`
}

// SubscriptionTermsSource is where a subscription's terms come from.
type SubscriptionTermsSource string

const (
	// SubscriptionTermsProvider: what its provider states it charges.
	SubscriptionTermsProvider SubscriptionTermsSource = "provider"
	// SubscriptionTermsPrice: its price's amount for its seats and cycle.
	SubscriptionTermsPrice SubscriptionTermsSource = "price"
)

// SubscriptionMRR is a subscription's monthly recurring revenue: its price's
// list amount normalised to a month, times its seats, in the price's
// currency. A pending subscription and one that has ended add zero; one
// canceled at period end adds its MRR until the end.
type SubscriptionMRR struct {
	Amount   catalog.Decimal  `json:"amount"`
	Currency catalog.Currency `json:"currency"`
	// Scheduled is the change waiting for a date, or null.
	Scheduled *ScheduledMRR `json:"scheduled"`
}

// ScheduledMRRKind is what a scheduled change does to MRR.
type ScheduledMRRKind string

const (
	// ScheduledMRRChurn is a cancellation at period end: the subscription
	// leaves MRR at its end.
	ScheduledMRRChurn ScheduledMRRKind = "churn"
	// ScheduledMRRContraction is a scheduled change to a lower price or fewer
	// seats, from the renewal it applies at.
	ScheduledMRRContraction ScheduledMRRKind = "contraction"
	// ScheduledMRRExpansion is a scheduled change to a higher price or more
	// seats.
	ScheduledMRRExpansion ScheduledMRRKind = "expansion"
)

// ScheduledMRR is a change of a subscription's MRR waiting for EffectiveAt.
// Amount is the change: negative for churn and contraction.
type ScheduledMRR struct {
	Kind        ScheduledMRRKind `json:"kind"`
	Amount      catalog.Decimal  `json:"amount"`
	EffectiveAt time.Time        `json:"effective_at"`
}

// MRRRiskReason is why a subscription's MRR is at risk.
type MRRRiskReason string

const (
	// MRRRiskPastDue is a declined renewal being retried.
	MRRRiskPastDue MRRRiskReason = "past_due"
	// MRRRiskNeedsPaymentMethod is a declined renewal that waits for a new
	// card: awaiting_method, or a provider's past due whose latest decline
	// asks for one.
	MRRRiskNeedsPaymentMethod MRRRiskReason = "needs_payment_method"
	// MRRRiskUnverified is a subscription whose provider state is unknown.
	MRRRiskUnverified MRRRiskReason = "unverified"
	// MRRRiskCardExpiring is a card OpenRails charges that expires before the
	// renewal it pays for.
	MRRRiskCardExpiring MRRRiskReason = "card_expiring"
	// MRRRiskDelinquent is a customer delinquent in the subscription's
	// currency: overdue usage past its grace.
	MRRRiskDelinquent MRRRiskReason = "delinquent"
)

// MRRRiskReasons is every MRRRiskReason, in the order a subscription lists
// them.
func MRRRiskReasons() []MRRRiskReason {
	return []MRRRiskReason{MRRRiskPastDue, MRRRiskNeedsPaymentMethod, MRRRiskUnverified, MRRRiskCardExpiring, MRRRiskDelinquent}
}

// MRRRisk is a subscription's MRR at risk: its reasons now, and the case
// they belong to, which began at Since for EntryReason. The at-risk amount is
// the subscription's MRR.
type MRRRisk struct {
	Reasons     []MRRRiskReason `json:"reasons"`
	EntryReason MRRRiskReason   `json:"entry_reason"`
	Since       time.Time       `json:"since"`
}

// ProviderScheduleSyncStatus is the derived freshness and confirmation state
// of a subscription's mirrored provider schedule.
type ProviderScheduleSyncStatus string

const (
	// ProviderScheduleSyncVerified means the provider schedule has a fresh
	// observation with no stale PSP episode, pending read, or overdue renewal.
	ProviderScheduleSyncVerified ProviderScheduleSyncStatus = "verified"
	// ProviderScheduleSyncUnverified means the schedule has been observed from
	// a roster/import or queued for verification, without a completed individual
	// provider read.
	ProviderScheduleSyncUnverified ProviderScheduleSyncStatus = "unverified"
	// ProviderScheduleSyncUnconfirmed means provider state cannot be relied on:
	// the PSP has an active stale episode, a preparatory read is pending, the
	// schedule has never been observed, or a live renewal boundary passed
	// without observation.
	ProviderScheduleSyncUnconfirmed ProviderScheduleSyncStatus = "unconfirmed"
)

// ProviderScheduleSyncStatuses is every ProviderScheduleSyncStatus.
func ProviderScheduleSyncStatuses() []ProviderScheduleSyncStatus {
	return []ProviderScheduleSyncStatus{
		ProviderScheduleSyncVerified,
		ProviderScheduleSyncUnverified,
		ProviderScheduleSyncUnconfirmed,
	}
}

// SubscriptionProviderSchedule is the read-time view of a subscription's
// mirrored provider schedule and derived sync standing. Merchant routes fill
// it for provider-backed subscriptions; customer /v1/me routes and engine-only
// subscriptions with no provider schedule leave it omitted.
type SubscriptionProviderSchedule struct {
	Status        string                     `json:"status,omitempty"`
	SyncStatus    ProviderScheduleSyncStatus `json:"sync_status"`
	ObservedAt    *time.Time                 `json:"observed_at,omitempty"`
	NextBillingAt *time.Time                 `json:"next_billing_at,omitempty"`
}

// SubscriptionDunning is a declined renewal's collection. Attempts counts
// the renewal's declined charges so far. RetriesLeft and FinalRetryAt follow the
// dunning policy the case opened under: the charges still to come if each
// declines, and when the last one runs; both are null when the provider runs
// the retries, and NextRetryAt is then the provider's next attempt when
// OpenRails knows it. NextRetryAt is null while nothing is scheduled. A subscription
// WaitingForNewCard is charged again only once the customer replaces the
// card, and is canceled at FinalRetryAt if none arrives. LastFailureReason is
// the latest decline's reason, null when none was recorded.
type SubscriptionDunning struct {
	// Paused means the merchant's write posture holds OpenRails' automatic
	// retries. The dates below remain the planned schedule, not a promise to
	// charge. False does not bypass other payment or provider checks.
	Paused bool `json:"paused"`
	// PauseReason is automatic_collection_paused (a limited write posture) or
	// provider_writes_disabled (readonly). A full posture clears this hold; a
	// provider-owned retry schedule is not paused by OpenRails' posture.
	PauseReason string `json:"pause_reason,omitempty"`
	// InvoiceID is the renewal invoice the case runs on: its dunning state
	// lives there, not on the subscription.
	InvoiceID         *InvoiceID     `json:"invoice_id"`
	Attempts          int            `json:"attempts"`
	RetriesLeft       *int           `json:"retries_left"`
	NextRetryAt       *time.Time     `json:"next_retry_at"`
	FinalRetryAt      *time.Time     `json:"final_retry_at"`
	WaitingForNewCard bool           `json:"waiting_for_new_card"`
	LastFailureReason *DeclineReason `json:"last_failure_reason"`
	// Amount and Currency are the renewal being collected, at its price for
	// its seats; both null when the price is unknown.
	Amount   *catalog.Decimal  `json:"amount"`
	Currency *catalog.Currency `json:"currency"`
	// Resumed marks a renewal missed while OpenRails was not collecting: its
	// attempts draw on the merchant's resumed_attempts_per_day.
	Resumed bool `json:"resumed"`
	// RetryReason explains why NextRetryAt was scheduled at its planned time;
	// omitted when no retry is scheduled.
	RetryReason *DunningRetryReason `json:"retry_reason,omitempty"`
	// ScheduledWindow is a human-readable summary of the local window chosen
	// for NextRetryAt (carrying no PII); omitted when none is scheduled.
	ScheduledWindow *string `json:"scheduled_window,omitempty"`
}

// SubscriptionAccess is how a customer currently holds paid access: Kind
// is subscription (the subscription itself) or entitlement (a standing
// entitlement window, e.g. a one-off purchase or an admin grant). SourceID is
// the source's own wire id: a SubscriptionID for a subscription or grace
// source, a PaymentID for a purchase, the host's declared id otherwise.
type SubscriptionAccess struct {
	Kind           string         `json:"kind"`
	ProductID      ProductID      `json:"product_id"`
	SourceType     string         `json:"source_type,omitempty"`
	SourceID       string         `json:"source_id,omitempty"`
	SubscriptionID SubscriptionID `json:"subscription_id,omitzero"`
	Rail           Rail           `json:"rail,omitempty"`
	StartsAt       time.Time      `json:"starts_at"`
	EndsAt         *time.Time     `json:"ends_at,omitempty"`
}

// ProductSummary names the product a subscription or payment is for. It is
// not the catalog Product: that one carries the product's current prices and
// entitlement spec, which are not about this subscription or payment, whose
// own price is beside it.
type ProductSummary struct {
	ID          ProductID `json:"id"`
	Key         string    `json:"key"`
	DisplayName string    `json:"display_name"`
	Description string    `json:"description"`
	TierGroup   *string   `json:"tier_group"`
	TierRank    int       `json:"tier_rank"`
	Archived    bool      `json:"archived"`
}

// CancelSubscriptionParams is the merchant's cancel: at period end (access
// kept for its purchased duration) or, with RevokeAccess, immediately. Both stop
// provider billing: the subscription is canceled now, and a provider stop
// the merchant's disarmed destructive actions hold waits for their arming.
type CancelSubscriptionParams struct {
	Reason       string `json:"reason"`
	RevokeAccess bool   `json:"revoke_access,omitempty"`
	// AccountDeletion marks the host's irrevocable account-deletion cancel.
	AccountDeletion bool `json:"account_deletion,omitempty"`
	// StopDunning ends a subscription in dunning (past_due) now, as a payment
	// that failed (dunning_exhausted): access ends, and its provider schedule's
	// stop waits while destructive provider actions are disarmed. Anything else
	// is refused subscription_not_active.
	StopDunning bool `json:"stop_dunning,omitempty"`
}

// SetSubscriptionPaymentMethodParams gives a subscription its own card, another
// of the customer's saved cards; null clears it so the subscription follows
// the customer's default card.
type SetSubscriptionPaymentMethodParams struct {
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
}

// CodeCustomerActionRequired: only the customer can take this action, through
// their own step (a wallet signature, the provider's hosted page, an
// authenticated payment). Nothing changed.
const CodeCustomerActionRequired ErrorCode = "customer_action_required"

// CodePaymentMethodPSPMismatch: the saved method the request named was vaulted
// by a different provider account than the one that owns the subscription
// (type invalid_request_error, 409). Provider vault references are
// account-scoped, so nothing was sent to the provider; collect the card again
// on the subscription's active provider account.
const CodePaymentMethodPSPMismatch ErrorCode = "payment_method_psp_mismatch"

// CurrencyAmount is a recurring or summary money total in one currency.
type CurrencyAmount struct {
	Amount   catalog.Decimal  `json:"amount"`
	Currency catalog.Currency `json:"currency"`
}

// DunningAgeBucket classifies how long a past_due subscription has been in dunning.
type DunningAgeBucket string

const (
	DunningAge0To3Days  DunningAgeBucket = "0_3d"
	DunningAge4To7Days  DunningAgeBucket = "4_7d"
	DunningAge8To14Days DunningAgeBucket = "8_14d"
	DunningAge15Plus    DunningAgeBucket = "15d_plus"
)

// DunningAgeBuckets is every DunningAgeBucket in display order.
func DunningAgeBuckets() []DunningAgeBucket {
	return []DunningAgeBucket{
		DunningAge0To3Days,
		DunningAge4To7Days,
		DunningAge8To14Days,
		DunningAge15Plus,
	}
}

// DunningBucket counts subscriptions and their normalized monthly recurring
// revenue per currency.
type DunningBucket struct {
	Count int              `json:"count"`
	MRR   []CurrencyAmount `json:"mrr"`
}

// DunningAgingBucket is one age slice of live recoverable past_due subscriptions.
type DunningAgingBucket struct {
	Bucket DunningAgeBucket `json:"bucket"`
	Count  int              `json:"count"`
	MRR    []CurrencyAmount `json:"mrr"`
}

// DunningSummary splits live recoverable dunning from non-recoverable
// involuntary churn along the 3-way decline action model (retry,
// fix_payment_method, non_recoverable).
type DunningSummary struct {
	// Recoverable is all live recoverable past_due subscriptions
	// (AutoRetrying + WaitingOnNewCard).
	Recoverable DunningBucket `json:"recoverable"`
	// AutoRetrying is live past_due subscriptions being retried automatically,
	// including ResumedBacklog cases awaiting their first retry.
	AutoRetrying DunningBucket `json:"auto_retrying"`
	// ResumedBacklog is the subset of AutoRetrying awaiting their first
	// resumed collection attempt.
	ResumedBacklog DunningBucket `json:"resumed_backlog"`
	// WaitingOnNewCard is live past_due subscriptions waiting on a replacement
	// card (fix_payment_method / awaiting_method).
	WaitingOnNewCard DunningBucket `json:"waiting_on_new_card"`
	// Aging breaks down live recoverable past_due subscriptions by age:
	// 0-3d, 4-7d, 8-14d, 15d+.
	Aging []DunningAgingBucket `json:"aging"`
	// NonRecoverable30d is involuntary churn in the last 30 days caused by a
	// non_recoverable decline (stolen_card, fraudulent, stop_recurring),
	// reported separately from the recoverable dunning pool.
	NonRecoverable30d DunningBucket `json:"non_recoverable_30d"`
}

// DunningPlan is the merchant's dunning summary and resumed dunning backlog as
// the merchant's daily budget will take it, for an operator to audit before
// collection runs: the resumed cases waiting for a first attempt in budget
// order, then the overdue NMI renewals no provider read has settled.
type DunningPlan struct {
	// AttemptsPerDay is the merchant's resumed_attempts_per_day.
	AttemptsPerDay int               `json:"attempts_per_day"`
	Cases          []DunningPlanCase `json:"cases"`
	// Truncated means more cases wait than the plan lists.
	Truncated bool `json:"truncated"`
	// Summary breaks down live recoverable dunning and recent non-recoverable
	// involuntary churn.
	Summary DunningSummary `json:"summary"`
}

// DunningPlanCase is one subscription of the backlog. Day is the budget day of
// its first attempt, 0 the first day collection runs, null when none is
// planned (it ends unpaid, or the budget is 0). AwaitingRead marks an overdue
// renewal no provider read has settled: the read resumes, renews or ends it.
// EndsUnpaid marks one last paid more than six months before, which its read
// ends without a charge. LastPaidAt is when its last paid period began.
type DunningPlanCase struct {
	SubscriptionID  SubscriptionID     `json:"subscription_id"`
	CustomerID      CustomerID         `json:"customer_id"`
	CustomerContact *CustomerContact   `json:"customer_contact,omitempty"`
	Status          SubscriptionStatus `json:"status"`
	LastPaidAt      *time.Time         `json:"last_paid_at"`
	Day             *int               `json:"day"`
	AwaitingRead    bool               `json:"awaiting_read"`
	EndsUnpaid      bool               `json:"ends_unpaid"`
}
