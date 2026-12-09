// Package retention holds how long OpenRails keeps each kind of row. The
// periods are constants: the same for every merchant and not configuration.
// Each table's comment in the
// baseline states its class (tables.go lists them):
//   - permanent: wallet transactions (owed usage included), wallet grants,
//     payments, invoices (usage invoices included), receipts, operation
//     authorizations, refusals, running charges,
//     maintenance runs, allowance and catalog grant revisions; also a collection that reached a provider, and a cost
//     observation while its operation is open;
//   - rows: deleted by the hourly cleanup;
//   - state: one row per thing that exists.
//
// Row periods: subscription_changes (but terms and pending changes) and payment_attempts 25 months;
// instruction-only
// actions 25 months after they last changed, and Stripe page or
// Solana wallet collections that expired with nothing paid 90 days past
// expiry (the rest are permanent); resolved incidents 12 months, a kept provider
// fact's body in an orphan item 540 days past its last sighting; expired
// checkout sessions with no collection 397 days;
// draft checkout sessions 30 days idle;
// the event log 90 days; webhook_events
// 90 days after completion; idempotency_keys at expiry; allowance_log 90 days;
// usage_streams 61 days
// after the last sync; usage_totals two days after their period is last read (UsageTotals after its start);
// signal_counts 90 days; settled non-subscription import_records raw payloads 180 days.
//
// The event store's ClickHouse tables expire by their TTLs (EventStoreTTLs):
// usage_events the deployment's Config.ClickHouse.EventsKeptDays (7 by
// default, the owner's choice) after ingestion, limit_usage's allowance
// windows 40 days after they end and a meter's charged usage
// ChargedUsage. usage_periods and
// usage_history have no TTL and name no invoker (a customer's erasure clears
// the raw events'); a merchant purge deletes their rows. What posted is in
// PostgreSQL, permanently, and no posting reads the store's rollups.
// The usage delivery payload is state and is deleted after acknowledgment.
//
// The cleanup job (openrails.cleanup_expired_data) deletes 1,000 rows per
// statement and at most 50,000 per merchant per pass. subscription_changes refuses other
// deletes (billing.guard_retention_delete, keyed on the
// openrails.retention_table setting).
//
// Vault card credential retention (PCI DSS v4 3.2.1): dead stored card
// credentials are erased from their vault by the hourly openrails.card_retention
// sweep while retaining the truncated metadata row in billing.payment_methods
// (closed cards after 30 days, confirmed stolen/fraud declines after 45 days,
// expired cards 13 months after the latest of expiry, last approved charge,
// last rotation or last dependency ending, and superseded handles in
// billing.retired_credentials after 7 days; capped at 1,000 erasures per
// merchant per day). Valid unexpired cards are kept until deleted by the
// customer or staff.
//
// What integrators see: a gate's usage may be dated up to UsageIngestWindow
// back, the events route's up to raw retention less a day; a
// usage stream answers resends for 61 days after its last sync; a spend window lasts
// the configured window; usage reports and series read the whole history by
// event type and meter, and by invoker the raw events'
// Config.ClickHouse.EventsKeptDays (7 days by default).
package retention
