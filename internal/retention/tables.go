package retention

// Class is how a table's rows leave it.
type Class string

const (
	// Permanent rows are never pruned: money, grants, owed usage, receipts and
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
	"eventlog_migrations":          {Class: State},
	"eventlog_events":              {Rows, "events expire after the configured event retention, independently of reader progress."},
	"eventlog_streams":             {Class: State},
	"eventlog_pending":             {Class: State},
	"destructive_actions":          {Permanent, permanent},
	"destructive_holds":            {Permanent, permanent},
	"notification_events":          {Rows, "rows are deleted after at least 90 days from inserted_at and never earlier than the configured event retention, independently of readers."},
	"notification_issue_revisions": {Class: State},
	"notification_channel_state":   {Class: State},
	// Money, grants, owed usage and receipts.
	"ledger_accounts":               {Permanent, permanent},
	"bank_accounts":                 {Permanent, permanent},
	"ledger_transfers":              {Permanent, permanent},
	"revenue_schedules":             {Permanent, permanent},
	"books_starts":                  {Permanent, permanent},
	"ledger_daily":                  {Permanent, permanent},
	"ledger_type_totals":            {Class: State},
	"ledger_rollup_pending":         {Class: State},
	"grants":                        {Permanent, permanent},
	"credit_grants":                 {Permanent, permanent},
	"credit_grant_events":           {Permanent, permanent},
	"credit_reversal_shares":        {Permanent, permanent},
	"ledger_units":                  {Permanent, permanent},
	"payments":                      {Permanent, permanent},
	"disputes":                      {Permanent, permanent},
	"fraud_reports":                 {Permanent, permanent},
	"provider_bills":                {Permanent, "permanent with the financial invoice."},
	"provider_schedules":            {Permanent, permanent},
	"provider_cycle_receipts":       {Permanent, permanent},
	"provider_charge_attributions":  {Permanent, permanent},
	"owed_items":                    {Permanent, permanent},
	"usage_receipts":                {Permanent, permanent},
	"usage_card_prints":             {Permanent, permanent},
	"unpriced_purchases":            {Permanent, permanent},
	"running_charges":               {Permanent, permanent},
	"solana_pay_receipts":           {Permanent, "permanent for credited and review receipts; an ignored receipt goes with its settled reference."},
	"catalog_applications":          {Permanent, permanent},
	"change_log":                    {Permanent, permanent},
	"maintenance_runs":              {Permanent, permanent},
	"destructive_run_before_images": {Permanent, permanent},
	"payment_method_versions":       {Permanent, permanent},
	"mandates":                      {Permanent, permanent},
	"price_migrations":              {Permanent, permanent},
	"scheduled_changes":             {Permanent, permanent},
	"mrr_movements":                 {Permanent, permanent},
	"mrr_movement_lines":            {Permanent, permanent},
	"mrr_risk_cases":                {Permanent, permanent},
	"mrr_risk_episodes":             {Permanent, permanent},
	"subscription_cancellations":    {Permanent, permanent},

	"subscription_billing_changes":      {Rows, "rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only."},
	"subscription_status_transitions":   {Rows, "rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only."},
	"provider_intents":                  {Rows, "finished intents that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an intent that moved or refused money, enrolled a membership or erased a card is permanent."},
	"operation_log":                     {Rows, "rows are deleted 25 months (761 days) after occurred_at."},
	"reconciliation_findings":           {Rows, "resolved findings are deleted 12 months (366 days) after they were resolved and last seen."},
	"invoice_attempts":                  {Rows, "attempts that expired without reaching a provider are deleted 90 days after expires_at; every other attempt is permanent."},
	"parked_provider_subscriptions":     {Rows, "released parks are deleted 90 days after released_at."},
	"invoices":                          {Rows, "unpaid canceled and expired invoices that never started a payment attempt are deleted 397 days after they closed; every other invoice is permanent."},
	"invoice_lines":                     {Rows, "deleted with their invoice."},
	"carts":                             {Rows, "carts are deleted 30 days after last_changed_at."},
	"webhook_events":                    {Rows, "completed events are deleted 90 days after completed_at."},
	"host_outbox":                       {Rows, "rows are deleted after at least 90 days from recorded_at and never earlier than the configured event retention, independently of readers."},
	"payment_attempts":                  {Rows, "rows are deleted 25 months (761 days) after attempted_at."},
	"rebill_cycles":                     {Rows, "rows are deleted 25 months (761 days) after due_at, once their attempts are gone."},
	"renewal_declines":                  {Class: State},
	"reported_attempts":                 {Rows, "renewal rows are deleted with their rebill cycle; checkout rows 25 months (761 days) after reported_at."},
	"idempotency_keys":                  {Rows, "rows are deleted at expires_at."},
	"customer_destructive_reservations": {Rows, "rows are deleted 24 hours after reserved_at."},
	"network_activity_daily":            {Class: State},
	"customer_paid_totals":              {Class: State},
	"limit_windows":                     {Rows, "rows are deleted a day after window_ends_at, 61 days after it once reached_at is set; a row without an end stays while its customer does."},
	"leases":                            {Rows, "rows are deleted 61 days after last_sync_at."},
	"lease_in_flight":                   {Rows, "rows; each sync replaces its lease's rows, close clears them, and they go with the lease."},
	"limit_adjustments":                 {Rows, "rows are deleted 61 days after created_at."},
	"solana_pay_references":             {Rows, "settled references are deleted after their 7-day watch window."},
	"webhook_health_daily":              {Rows, "rows are deleted 13 months (397 days) after day_at."},
	"customer_messages":                 {Rows, "rows are deleted two years (731 days) after created_at."},
	"provider_listed_rebills":           {Rows, "rows are deleted 90 days after listed_at."},
	"usage_totals":                      {Rows, "rows are deleted a day after their period's late usage window closes (36 days after period_ends_at), once none of the period's rows is unposted."},

	"merchants":                        {Class: State},
	"merchant_slug_aliases":            {Class: State},
	"merchant_controls":                {Class: State},
	"book_identity":                    {Class: State},
	"event_store":                      {Class: State},
	"usage_pending":                    {Class: State},
	"periodic_leases":                  {Class: State},
	"merchant_leases":                  {Class: State},
	"solana_crankers":                  {Class: State},
	"dashboard_configs":                {Class: State},
	"customer_contacts":                {Class: State},
	"psp_imports":                      {Class: State},
	"psp_import_records":               {Class: State},
	"psp_import_basis":                 {Class: State},
	"psp_import_mappings":              {Class: State},
	"provider_catalog_objects":         {Class: State},
	"provisioning_tokens":              {Class: State},
	"customers":                        {Class: State},
	"customer_invoice_profiles":        {Class: State},
	"customer_low_balance_lines":       {Class: State},
	"customer_delinquency":             {Class: State},
	"custodians":                       {Class: State},
	"psps":                             {Class: State},
	"psp_customers":                    {Class: State},
	"products":                         {Permanent, permanent},
	"product_entitlements":             {Permanent, permanent},
	"prices":                           {Permanent, permanent},
	"price_psp_bindings":               {Class: State},
	"catalog_meters":                   {Class: State},
	"catalog_field_owners":             {Class: State},
	"price_keys":                       {Class: State},
	"catalog_rate_cards":               {Class: State},
	"catalog_limits":                   {Class: State},
	"catalog_product_limits":           {Class: State},
	"customer_limit_overrides":         {Class: State},
	"payment_methods":                  {Class: State},
	"subscriptions":                    {Class: State},
	"subscription_verifications":       {Class: State},
	"subscription_end_claims":          {Class: State},
	"subscription_paid_through_claims": {Class: State},
	"access_reports":                   {Class: State},
	"access_report_lines":              {Class: State},
	"stored_card_checks":               {Class: State},
	"stripe_fee_reads":                 {Class: State},
	"stripe_payout_reads":              {Class: State},
	"solana_subscriptions":             {Class: State},
	"product_access":                   {Class: State},
	"money_settings":                   {Class: State},
	"balance_watches":                  {Class: State},
	"psp_refresh_watermarks":           {Class: State},
	"psp_freshness":                    {Class: State},
	"webhook_health":                   {Class: State},
	"nmi_bulk_checkpoints":             {Class: State},
	"psp_reads":                        {Class: State},
	"subscription_mrr":                 {Class: State},
	"reconciliation_state":             {Class: State},
	"ownership_claims":                 {Class: State},
}

// EventStoreTTLs are how long the event store keeps each usage table, as its
// migrations' TTLs state them.
var EventStoreTTLs = map[string]string{
	"usage_events":  "90 days after occurred_at",
	"limit_usage":   "a day after the window ends; a window without an end is kept",
	"usage_history": "kept: no TTL, by UTC quarter hour; a merchant purge deletes its rows",
}
