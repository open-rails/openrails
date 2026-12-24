package retention

// Class is how a table's rows leave it.
type Class string

const (
	// Permanent rows are never pruned: money, wallet grants, owed usage, receipts and
	// the records they depend on.
	Permanent Class = "permanent"
	// Rows tables delete rows past a period, in bounded batches.
	Rows Class = "rows"
	// State tables hold what currently exists (configuration, entities,
	// cursors): one row per thing, gone only when the thing is.
	State Class = "state"
)

// Table is one table's retention. Rule is the sentence its table comment
// carries after "Retention: "; State tables carry none.
type Table struct {
	Class Class
	Rule  string
}

const permanent = "permanent, never pruned."

// Tables classifies every table of the schema; TestTablesMatchSchema holds it
// to api/schema.txt and the tables' comments.
var Tables = map[string]Table{
	"eventlog_events":     {Rows, "events expire after the configured event retention, independently of reader progress."},
	"eventlog_streams":    {Class: State},
	"destructive_actions": {Permanent, permanent},
	// Money, credit grants, owed usage and receipts.
	"credit_transactions":     {Permanent, permanent},
	"credit_balances":         {Class: State},
	"receivables":             {Class: State},
	"usage_accounts":          {Class: State},
	"credit_grants":           {Permanent, permanent},
	"commits":                 {Permanent, permanent},
	"commit_installments":     {Permanent, permanent},
	"payments":                {Permanent, permanent},
	"disputes":                {Permanent, permanent},
	"usage_sessions":          {Permanent, permanent},
	"merchant_config_changes": {Permanent, permanent},
	"maintenance_runs":        {Permanent, permanent},
	"mandates":                {Permanent, permanent},
	"price_migrations":        {Permanent, permanent},
	"price_migration_notices": {Permanent, permanent},
	// What billing judges allowances with overage charge by: the
	// definitions and grants in force at each use.
	"catalog_allowance_versions": {Permanent, permanent},
	"catalog_grants":             {Permanent, permanent},

	"subscription_changes":           {Permanent, permanent},
	"subscription_facts":             {Permanent, permanent},
	"provider_schedule_observations": {Permanent, permanent},
	"actions":                        {Rows, "finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release) are deleted 90 days after they last changed, except provider stops referenced by open incident items; all other actions are permanent."},
	"payment_collections":            {Rows, "a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent."},
	"incidents":                      {Rows, "resolved incidents are deleted 12 months (366 days) after they were resolved and last seen."},
	"incident_notice_groups":         {Class: State},
	"incident_items":                 {Rows, "deleted with their incident; a kept body is dropped when its item is placed, and 540 days after it was last seen, its open item then clearing."},
	"invoices":                       {Permanent, permanent},
	"invoice_lines":                  {Rows, "deleted with their invoice."},
	"usage_line_postings":            {Rows, "deleted with their invoice line."},
	"checkout_sessions":              {Rows, "a draft is deleted 30 days after its last change (expires_at); an expired session with no collection or payment is deleted 90 days after expiry; all other sessions are permanent."},
	"checkout_session_lines":         {Rows, "deleted with their checkout session."},
	"checkout_session_tax_lines":     {Rows, "deleted with their checkout session."},
	"webhook_events":                 {Rows, "completed events are deleted 90 days after completed_at."},
	"payment_attempts":               {Permanent, permanent},
	"idempotency_keys":               {Rows, "rows are deleted at expires_at."},
	"customer_sessions":              {Rows, "rows are deleted 24 hours after expires_at."},
	"allowance_log":                  {Rows, "rows are deleted 90 days after created_at."},
	"usage_streams":                  {Rows, "rows are deleted 61 days after last_sync_at."},
	"signal_counts":                  {Rows, "rows are deleted 90 days after hour_at."},
	"usage_totals":                   {Rows, "rows are deleted two days after their period is last read, 113 days after period_starts_at."},

	"merchants":                    {Class: State},
	"book_identity":                {Class: State},
	"replicas":                     {Class: State},
	"dashboard_configs":            {Class: State},
	"imports":                      {Class: State},
	"import_records":               {Rows, "settled non-subscription records (customer, transaction, payment_method, grant, purchase in landed or ended state) have their raw facts and data payloads scrubbed 180 days after updated_at; provenance rows and subscription records are kept."},
	"customers":                    {Class: State},
	"customer_addresses":           {Class: State},
	"customer_contacts":            {Class: State},
	"notice_circuits":              {Class: State},
	"card_vaults":                  {Class: State},
	"psps":                         {Class: State},
	"psp_deletions":                {Class: State},
	"psp_customers":                {Class: State},
	"products":                     {Permanent, permanent},
	"prices":                       {Permanent, permanent},
	"customer_price_overrides":     {Permanent, permanent},
	"usage_price_reactivations":    {Permanent, permanent},
	"discounts":                    {Permanent, permanent},
	"discount_codes":               {Permanent, permanent},
	"discount_redemptions":         {Permanent, permanent},
	"customer_discounts":           {Rows, "expired and revoked attachments are deleted 90 days after updated_at; active and redeemed attachments are kept."},
	"subscription_discounts":       {Class: State},
	"merchant_document_sequences":  {Class: State},
	"credit_notes":                 {Permanent, permanent},
	"credit_note_lines":            {Permanent, permanent},
	"duplicate_refund_requests":    {Permanent, permanent},
	"duplicate_resolutions":        {Permanent, permanent},
	"shipping_rates":               {Permanent, permanent},
	"invoice_tax_lines":            {Permanent, permanent},
	"usage_event_corrections":      {Permanent, permanent},
	"usage_backfill_jobs":          {Rows, "completed, discarded, and failed jobs without persisted closed-period diffs are deleted 90 days after completed_at."},
	"usage_backfill_diffs":         {Permanent, permanent},
	"usage_rating_failures":        {Rows, "resolved or expired failures are deleted 90 days after resolved_at."},
	"usage_rating_watermarks":      {Class: State},
	"price_psp_bindings":           {Class: State},
	"solana_plans":                 {Class: State},
	"catalog_meters":               {Class: State},
	"catalog_allowances":           {Class: State},
	"allowance_balances":           {Class: State},
	"allowance_charge_checkpoints": {Class: State},
	"payment_methods":              {Class: State},
	"retired_credentials":          {Class: State},
	"subscriptions":                {Class: State},
	"subscription_items":           {Class: State},
	"stored_card_checks":           {Class: State},
	"product_access":               {Class: State},
	"psp_sync_state":               {Class: State},
	"psp_reads":                    {Class: State},
	"provider_schedules":           {Rows, "canceled or absent tombstones older than 90 days whose local subscription is ended (or absent) are pruned; active, past_due, paused, and recent tombstones are kept."},
	// Rebuildable MRR projection tables derived deterministically from primary
	// billing truth; rebuilt on write/restore and removed on merchant purge.
	"mrr_movements":      {Class: State},
	"mrr_movement_lines": {Class: State},
}

// EventStoreTTLs are how long the event store keeps each usage table, as its
// migrations' TTLs state them.
var EventStoreTTLs = map[string]string{
	"usage_events":       "Config.ClickHouse.EventsKeptDays (7) after ingested_at, by whole days",
	"usage_events_by_id": "max(Config.ClickHouse.EventsKeptDays, 40) after ingested_at, by whole days",
	"raw_usage_events":   "max(Config.ClickHouse.EventsKeptDays, 30) after ingested_at, by whole days; decoupled raw usage telemetry before rating",
	"usage_periods":      "kept: no TTL, per pricing period, meter cell and price version; a merchant purge deletes its rows",
	"usage_periods_tail": "7 days after ingest_window; pre-aggregated tail for view reads, a merchant purge deletes its rows",
	"limit_usage":        "an allowance window 40 days after it ends and a meter's charged usage 180 days; a window without an end is kept",
	"limit_usage_tail":   "7 days after ingest_window; pre-aggregated tail for view reads, a merchant purge deletes its rows",
	"usage_history":      "kept: no TTL, by UTC quarter hour; a merchant purge deletes its rows",
}
