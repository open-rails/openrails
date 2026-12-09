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
	// SignalCounts keeps a counted signal's hourly count 90 days: a rule's
	// baseline reaches back 28.
	SignalCounts = 90 * Day
	// AllowanceLog keeps an exact change to an allowance balance 90 days: a
	// consume's retry with its Idempotency-Key replays it, and its reversal
	// finds it, that long.
	AllowanceLog = 90 * Day
	// UsageStreams keeps a usage stream 61 days past its last sync, past the
	// ingest window: an event a forgotten stream's gate moves to its current
	// stream is older than the window, and refused.
	UsageStreams = 61 * Day
	// UsageReadWindow is how long after its start a pricing period's usage
	// is read: past its longest length, the ingest window and a margin for
	// deliveries and postings that run late, no usage reaches it.
	UsageReadWindow = MaxPricingPeriod + UsageIngestWindow + UsageLateMargin
	// UsageTotals keeps a period's posted positions UsageTotalsMargin past
	// its read window: a read on a clock behind the cleanup's never finds
	// the store's total of a period without what posted of it.
	UsageTotals = UsageReadWindow + UsageTotalsMargin
	// ChargedUsage keeps what billing judges allowances with overage charge
	// over (a meter's charged usage in the event store) 180 days past each
	// bucket's end: a period is read UsageReadWindow, from the windows
	// holding its start, up to a pricing period earlier.
	ChargedUsage = UsageReadWindow + MaxPricingPeriod + 7*Day
	// UsageTotalsMargin is how far a reader's clock may trail the cleanup's.
	UsageTotalsMargin = 2 * Day
	// MaxPricingPeriod is the longest a pricing period runs: a month, two when
	// a usage-billed customer's anchor moves mid-period, and never more
	// however often it moves (the bill date is clamped to it).
	MaxPricingPeriod = 62 * Day
	// UsageLateMargin is how late a delivery or a posting of usage may run
	// and still be read.
	UsageLateMargin = 14 * Day
	// CheckoutDrafts keeps a draft checkout session 30 days past its last
	// change.
	CheckoutDrafts = 30 * Day
	// ResolvedIncidents keeps a resolved incident 12 months past its
	// resolution and its last sighting.
	ResolvedIncidents = 366 * Day
	// KeptFacts keeps a provider event's or charge's body an orphan item
	// holds for its cause 540 days past its last sighting, the longest card
	// network dispute window; placing it drops it at once.
	KeptFacts = 540 * Day
	// CustomerSessions keeps expired browser sessions 24 hours past expires_at
	// so recently expired tokens still answer credential_expired before storage
	// is reclaimed.
	CustomerSessions = Day
	// UsageRatingFailures keeps resolved or expired raw-usage rating failures
	// 90 days past resolved_at.
	UsageRatingFailures = 90 * Day
	// UsageBackfillJobs keeps terminal completed or failed usage backfill jobs
	// 90 days past completed_at.
	UsageBackfillJobs = 90 * Day
	// CustomerDiscounts keeps terminal expired or revoked customer discount
	// attachments 90 days past updated_at.
	CustomerDiscounts = 90 * Day
	// ImportRecordPayloads keeps raw JSONB facts and data payloads on settled
	// non-subscription import records 180 days past updated_at before scrubbing
	// them while retaining provenance columns.
	ImportRecordPayloads = 180 * Day
)

// Stored card credential retention periods and daily sweep budget. These are
// deployment-wide constants (not per-merchant configuration) implementing the
// PCI DSS v4 3.2.1 vault retention schedule.
const (
	// ClosedCardRetention erases a card's vault credential 30 days after the
	// issuer reports the account closed (including Mastercard contact-cardholder
	// advice, which normalizes to closed).
	ClosedCardRetention = 30 * Day
	// CompromisedCardRetention erases a card's vault credential 45 days after a
	// confirmed stolen-card or fraud decline with no subsequent approval or
	// rotation, allowing one account-updater cycle for a reissue first.
	CompromisedCardRetention = 45 * Day
	// ExpiredCardRetentionMonths erases an expired card's vault credential 13
	// calendar months after the latest of its expiry, last approved charge,
	// last rotation, or last dependency ending.
	ExpiredCardRetentionMonths = 13
	// SupersededCredentialRetention erases an orphaned vault handle recorded in
	// billing.retired_credentials 7 days after a token rotation or custody remap.
	SupersededCredentialRetention = 7 * Day
	// CardRetentionBlockedRecheck reschedules a due card whose erasure is held
	// by an active dependency or blocker.
	CardRetentionBlockedRecheck = 30 * Day
	// CardRetentionDailyCap bounds automated vault erasures per merchant per
	// rolling 24-hour window, independent of the destructive-action breaker.
	CardRetentionDailyCap = 1000
)

// CardExpiryAt returns the instant a card's expiration month ends in UTC (the
// first moment of the following month). Returns false when month or year is
// absent or out of range; unknown-expiry cards never qualify as expired.
func CardExpiryAt(year, month int) (time.Time, bool) {
	if month < 1 || month > 12 || year < 2000 || year > 2199 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month)+1, 1, 0, 0, 0, 0, time.UTC), true
}

// ExpiredCardDueAt returns anchor plus ExpiredCardRetentionMonths (13 calendar
// months) in UTC.
func ExpiredCardDueAt(anchor time.Time) time.Time {
	return anchor.UTC().AddDate(0, ExpiredCardRetentionMonths, 0)
}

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
// payment_collections_abandoned_idx and DeleteAbandonedCollectionsBefore list the
// same types.
var AbandonedCollectionTypes = []string{"stripe_checkout", "solana_pay"}

// OutboxIntentTypes are the operational actions that did not move or refuse
// money, enroll a membership, confirm a recurring mandate, erase a saved card,
// register a checkout origin, or act as a durable migration/suppression guard:
// once finished, nothing reads them back, and they are deleted after
// ProviderWrites. Every other intent type is permanent. The cleanup queries
// name exactly these types and the partial index actions_updated_at_idx covers
// them (TestOutboxIntentTypesAreOneList); a handler runs each
// (TestOutboxIntentTypesHaveHandlers in internal/app).
var OutboxIntentTypes = []string{
	"account_updater",
	"nmi_card_vault",
	"nmi_payment_source_update",
	"nmi_schedule_pause",
	"nmi_vault_discard",
	"price_migration_release",
	"provider_cancel",
	"reconcile_apply",
	"stripe_resume_subscription",
}
