// Package retention holds how long OpenRails keeps each kind of row. The
// periods are constants: the same for every merchant and not configuration.
// Each table's comment in the
// baseline states its class (tables.go lists them):
//   - permanent: balance transactions (owed usage included), credit lots,
//     payments, invoices (usage invoices included), receipts, operation
//     authorizations, refusals, running charges,
//     maintenance runs; also a collection that reached a provider, and a cost
//     observation while its operation is open;
//   - rows: deleted by the hourly cleanup;
//   - state: one row per thing that exists.
//
// Row periods: subscription_changes (but terms and pending changes) and payment_attempts 25 months;
// instruction-only
// provider_intents 25 months after they last changed, and Stripe page or
// Solana wallet collections that expired with nothing paid 90 days past
// expiry (the rest are permanent); resolved incidents 12 months, a kept provider
// fact's body in an orphan item 540 days past its last sighting; expired
// checkout sessions with no collection 397 days;
// carts 30 days idle;
// the event log 90 days; webhook_events
// 90 days after completion; idempotency_keys at expiry; limit_windows a day after
// window_ends_at, a staff reset 61 days after it started (usage settled after a
// window ended counts toward none); consumptions a day after window_ends_at;
// usage_streams with their usage holds 61 days
// after the last sync; usage_totals two days after their period is last read (UsageTotals after its start);
// webhook_health_daily 13 months.
//
// The event store's ClickHouse tables expire by their TTLs (EventStoreTTLs):
// usage_events the deployment's Config.ClickHouse.EventsKeptDays (7 by
// default, the owner's choice) after ingestion, limit_usage a day after its
// window ends (a window without an end stays). usage_periods and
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
// What integrators see: usage may be dated up to UsageIngestWindow back; a
// usage stream answers resends for 61 days after its last sync; a spend window lasts
// the configured window; usage reports and series read the whole history by
// event type and meter, and by invoker the raw events' 90 days.
package retention
