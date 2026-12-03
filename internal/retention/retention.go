package retention

import (
	"math"
	"time"
)

// Day is the unit row periods are counted in. The baseline's delete guards
// carry the same number of days, so a month is never 28 days in one place and
// 31 in another.
const Day = 24 * time.Hour

const (
	// UsageIngestWindow is how far back usage may be dated when it is taken
	// in.
	UsageIngestWindow = 35 * Day
	// UsageClockSkew is how far ahead of the server clock usage may be dated.
	UsageClockSkew = 5 * time.Minute
)

// Row periods. Where a table refuses ad-hoc deletes, its trigger in the
// baseline declares the same number of days.
const (
	// EventLog is the event log's lifetime, independent of readers.
	EventLog = 90 * Day
	// SubscriptionChanges keeps a subscription's change log 25 months.
	SubscriptionChanges = 761 * Day
	// ProviderWrites keeps a finished outbox intent (OutboxIntentTypes) 25
	// months.
	ProviderWrites = 761 * Day
	// PaymentAttempts keeps payment attempts, and so the renewals they make,
	// and NMI history months 25 months.
	PaymentAttempts = 761 * Day
	// AbandonedCollections keeps a Stripe page or Solana wallet collection
	// (AbandonedCollectionTypes) that expired with nothing paid 90 days past
	// its expiry.
	AbandonedCollections = 90 * Day
	// AbandonedCheckouts keeps an expired checkout session with no payment and
	// no collection 397 days past its expiry: the checkout funnel
	// compares a month with the same month a year before.
	AbandonedCheckouts = 397 * Day
	// MetricCounters keeps a daily webhook-health count 13 months: a month is
	// compared with a year before.
	MetricCounters = 397 * Day
	// OrphanState keeps the deployment-global lease of a periodic kind no
	// fleet has scheduled for 30 days.
	OrphanState = 30 * Day
	// LimitWindows keeps a first-use window's start a day past its end:
	// nothing reads a window once it is over (late usage counts toward no
	// window that ended), and the day covers clock skew between OpenRails and
	// the event store and the syncs in flight at the end. Its counter (the
	// event store's limit_usage) expires as long after the end.
	LimitWindows = Day
	// Leases keeps a gate's lease 61 days past its last sync, so its late
	// reports and replays still resolve.
	Leases = 61 * Day
	// LimitResets keeps a staff reset's window start 61 days: a retry with its
	// source_id replays it.
	LimitResets = 61 * Day
	// UsageTotals keeps a pricing period's running totals a day past its late
	// usage window: no usage enters the period after the window, and the day
	// covers the syncs in flight at its close.
	UsageTotals = UsageIngestWindow + Day
	// Carts keeps a cart 30 days past its last change.
	Carts = 30 * Day
	// ResolvedFindings keeps a resolved reconciliation finding 12 months past
	// its resolution and its last sighting.
	ResolvedFindings = 366 * Day
	// KeptFacts keeps a provider event's or charge's body an orphan record
	// holds for its cause 540 days past its last sighting, the longest card
	// network dispute window; placing it drops it at once.
	KeptFacts = 540 * Day
	// CustomerMessages keeps delivery records for two years for processor case review.
	CustomerMessages = 731 * Day
)

// Days is a period as the whole days the sweep statements take.
func Days(period time.Duration) int32 {
	days := period / Day
	if days < 0 {
		return 0
	}
	if days > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(days)
}

// AbandonedCollectionTypes are the waiting collections that, expired with
// nothing paid, can no longer take money: a Stripe Checkout Session closes
// with its page, and a Solana reference stops being watched. A CCBill
// FlexForm link never expires, so its collection is kept for a sale on it.
// provider_intents_abandoned_idx and DeleteAbandonedCollectionsBefore list the
// same types.
var AbandonedCollectionTypes = []string{"stripe_checkout", "solana_pay"}

// OutboxIntentTypes are the provider intents that only carried an instruction
// to a provider: once finished, nothing reads them back, and they are deleted
// after ProviderWrites. Every other intent type is the record of money moved
// or refused, a membership enrolled, a card erased or a checkout origin
// registered, and is permanent. The partial index
// provider_intents_updated_at_idx and the cleanup query
// DeleteFinishedOutboxIntentsBefore list the same types; nothing checks them.
var OutboxIntentTypes = []string{
	"nmi_delete_subscription",
	"stripe_cancel_subscription",
	"stripe_resume_subscription",
	"ccbill_cancel_subscription",
	"nmi_payment_method_update",
	"nmi_payment_source_update",
	"nmi_schedule_pause",
	"nmi_card_vault",
	"network_token",
	"stripe_archive_price",
	"stripe_archive_product",
	"solana_sunset_plan",
	"account_updater",
}
