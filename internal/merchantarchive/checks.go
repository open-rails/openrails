package merchantarchive

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchantarchive/contract"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Every OpenRails-owned table has an explicit decision. These are deployment/operations
// data or unsupported opaque evidence, not additional archive row profiles.
var excludedTables = map[string]string{
	"eventlog_migrations":               "shared event-log schema version ledger",
	"eventlog_events":                   "retained deployment facts; readers resynchronize at the destination",
	"eventlog_streams":                  "deployment cursor identity; never import source cursors",
	"customer_destructive_reservations": "rolling-day abuse reservations; never imported or reset by merchant restore",
	"destructive_actions":               "deployment command admissions; never imported, re-exported or reset by merchant restore",
	"destructive_holds":                 "deployment incident authority and clears; never imported or reset by merchant restore",
	"notification_events":               "private producer deduplication journal; retained public facts and receiving applications own delivery",
	"notification_issue_revisions":      "account-notification ordering transferred explicitly, not financial history",
	"notification_channel_state":        "destination restore guard; cleared only by RestoreNotificationOrdering",
	"merchants":                         "destination identity is explicitly provisioned",
	"merchant_slug_aliases":             "former names are directory identity, not billing history",
	"periodic_leases":                   "deployment-wide fleet leases on periodic work",
	"merchant_leases":                   "a running pull's lease at the source; the destination's pulls take their own",
	"solana_crankers":                   "the deployment's Solana cranker pins",
	"book_identity":                     "the deployment's database identity",
	"event_store":                       "the deployment's event store identity",
	"merchant_controls":                 "operator controls: export sets the source's writes readonly, restore the destination's; never moved",
	"psp_sync_state":                    "the source's reads and webhooks: a restore opens a stale episode until the destination reads", "webhook_health_daily": "telemetry",
	"leases":                        "gate leases: a live one refuses the archive, and gates sync new ones at the destination",
	"lease_in_flight":               "what live gates report in flight: a live lease refuses the archive, and gates report afresh at the destination",
	"payment_attempts":              "decline analytics, kept 25 months; money is payments and provider_intents",
	"rebill_cycles":                 "rebill analytics: expected rebills, derived from subscriptions",
	"idempotency_keys":              "short-lived request claims and replays, not moved: a replay at the destination reruns against the moved sessions and provider_intents; money is provider_intents and webhook_events",
	"dashboard_configs":             "presentation",
	"customer_contacts":             "a copy of the merchant's directory; the directory provisions the destination again",
	"customer_messages":             "the source deployment's delivery log: a restore sends nothing again, and the destination logs what it sends",
	"provisioning_tokens":           "credentials; the destination mints its own",
	"carts":                         "a customer's basket, not billing history: priced live, it holds no money and the customer fills it again at the destination",
	"operation_log":                 "the source deployment's record of the provider operations it ran: operator evidence, never moved",
	"reconciliation_findings":       "operator observations",
	"finding_subjects":              "operator observations: the records a finding affects",
	"destructive_run_before_images": "unsupported byte-exact undo history; any rows refused",
	"subscription_verifications":    "derived: re-detected from unverified subscriptions",
	"stored_card_checks":            "derived: re-planned from subscriptions",
	"psp_reads":                     "transient: reads waiting on a PSP; the destination's imports and reads queue their own",
	"solana_pay_references":         "transient Solana Pay watch state; pending references refuse the archive",
	"solana_pay_receipts":           "Solana transfer receipts; credited transfers are archived as payments, unresolved reviews refuse the archive",

	"price_keys":                    "derived: a restore rebuilds it from the restored prices and their links",
	"network_activity_daily":        "derived: rebuilt from the payments, disputes and fraud_reports restored (paymentlog.Rebuild)",
	"customer_paid_totals":          "derived: rebuilt from the payments restored (paymentlog.Rebuild)",
	"balance_watches":               "derived: when a watched balance is next looked at; restore watches every prepaid balance and running charge again",
	"imports":                       "import working state: the destination imports its book and pulls its PSPs again",
	"import_records":                "import working state: what each source id landed as; the destination imports again",
	"provider_catalog_objects":      "provider observations; the destination observes again",
	"provider_listed_rebills":       "provider observations: the rebills a CCBill read listed; the destination reads again",
	"parked_provider_subscriptions": "converge working state: the next provider event parks again",
	"ledger_type_totals":            "derived: rebuilt from the transfers restored (books.RebuildRollups), and the restore check proves it",
	"ledger_daily":                  "derived: rebuilt from the transfers restored (books.RebuildRollups), and the restore check proves it",
}

// Explicit exclusions cover only these reviewed columns. A later column is
// unclassified even on a diagnostic table and must receive a new decision.
var excludedColumns = map[string]string{
	"eventlog_migrations":               "version",
	"eventlog_events":                   "source scope position id boundary event_source event_type version occurred_at recorded_at subject_type subject_id data merchant_id",
	"eventlog_streams":                  "source scope epoch position head_id pruned_through pruned_id recorded_at merchant_id",
	"customer_destructive_reservations": "merchant_id action_key customer_id kind reserved_at",
	"destructive_actions":               "merchant_id id admission_sequence kind target action_key request_digest origin actor_issuer actor_id actor_key credential units admitted_at state started_at finished_at completion_sequence result",
	"destructive_holds":                 "merchant_id id scope scope_key actor_issuer actor_id credential action_kind target window_name observed requested ceiling opened_at cleared_at clear_through_sequence cleared_by_issuer cleared_by_id clear_reason",
	"book_identity":                     "singleton system_identifier database_oid schema_oid armed_by armed_at book_id tagging_started_at",
	"event_store":                       "singleton store_id attached_at",
	"merchant_controls":                 "merchant_id writes rebills_held destructive_armed first_pull_completed_at changed_by reason changed_at",
	"periodic_leases":                   "kind holder expires_at claimed_at",
	"merchant_leases":                   "merchant_id kind holder expires_at claimed_at",
	"solana_crankers":                   "name public_key pinned_at",
	"merchants":                         "id slug status permission_group_id tenant_id created_at updated_at deleted_at retired_at group_release_completed_at catalog_revision slug_changed_at",
	"merchant_slug_aliases":             "slug merchant_id expires_at created_at",
	"psp_sync_state":                    "merchant_id psp_id custodian_id read_at failing_since failed_at failure stale_since notified_at caught_up_at catch_up last_webhook_at last_pull_at created_at updated_at",
	"webhook_health_daily":              "merchant_id psp_id custodian_id day_at rejected drift",
	"leases":                            "merchant_id id created_at last_sync_at settled_through_n closed_at receipts",
	"lease_in_flight":                   "merchant_id lease_id customer_id limit_key unit amount updated_at",
	"payment_attempts":                  "id merchant_id customer_id psp_id rail kind owner card_entry source observed_via reason action response_code response_text transaction_id avs_result cvv_result card_brand card_last4 token_type amount currency attempted_at purchase_id purchase_target subscription_id payment_method_id payment_id provider_intent_id step created_at cycle_id card_bin issuer_code issuer_text mandate_id sent_initial_transaction_id invoice_id outcome decline_cause advice_code network_advice_code client_network",
	"rebill_cycles":                     "id merchant_id subscription_id customer_id psp_id rail owner due_at amount currency created_at missed_at miss_reason",
	"idempotency_keys":                  "merchant_id operation idempotency_key status token claims result error lease_expires_at expires_at created_at updated_at",
	"carts":                             "merchant_id customer_id lines last_changed_at created_at",
	"dashboard_configs":                 "merchant_id layout updated_at updated_by",
	"customer_contacts":                 "merchant_id customer_id email display_name user_name active provisioned_at directory_updated_at created_at updated_at",
	"customer_messages":                 "merchant_id id customer_id event_id event_type channel status attempts last_error_code recipient sent_at created_at updated_at",
	"provisioning_tokens":               "merchant_id id name declared token_sha256 last_used_at created_at",
	"notification_events":               "merchant_id id customer_id event_type data created_at inserted_at",
	"notification_issue_revisions":      "merchant_id customer_id issue_key revision withdrawn source_event",
	"notification_channel_state":        "merchant_id restore_required",
	"operation_log":                     "merchant_id id occurred_at actor source object_type object_id action changes reason request_id operation_id rail psp_id custodian_id subscription_id",
	"subscription_verifications":        "merchant_id subscription_id unverified_at reads last_read_at last_error",
	"stored_card_checks":                "merchant_id payment_method_id due_at",
	"psp_reads":                         "merchant_id subscription_id psp_id reason due_at attempts last_error created_at updated_at",
	"imports":                           "merchant_id id kind psp_id rail status as_of imported updated skipped blocked rules history_since history_through applied_at apply_requested_by error error_code created_at updated_at",
	"import_records":                    "merchant_id id import_id kind source_id psp_id provider_ref customer_id object_id state reason customer_ref subscription_ref occurred_at facts data linked_via manual_customer_id manual_price_id pending_end created_at updated_at",
	"solana_pay_references":             "merchant_id reference invoice_attempt_id kind status expires_at watch_ends_at next_poll_at signature seen_until scan_stack scan_below built_transaction built_valid_height created_at updated_at",
	"solana_pay_receipts":               "merchant_id reference signature invoice_attempt_id disposition review_reason recipient token_mint expected_amount received_amount payer landed_at payment_id resolved_at resolution created_at",
	"reconciliation_findings":           "id merchant_id finding_type rail psp_id cause_key severity status recommended_action first_seen_run last_seen_run last_seen_at resolved_at resolution operator_notes created_at updated_at evidence resolved_by notified_at notified_severity change source evidence_digest approval_run_id import_id dismissed_at episode opened_at previous_resolved_at subject_count alert_pending_at notified_episode acknowledged_episode acknowledged_at acknowledged_by snoozed_until snoozed_episode snoozed_severity snoozed_by last_subject_key",
	"finding_subjects":                  "merchant_id finding_id finding_type subject_key last_seen_at cleared_at evidence created_at updated_at dismissed_at dismissed_by",
	"destructive_run_before_images":     "id merchant_id destructive_run_id table_name row_id before captured_at restored_at destructive_run_class after_lifecycle_rev",

	"price_keys":                    "merchant_id product_id key revision created_at updated_at",
	"customer_paid_totals":          "merchant_id customer_id currency net_paid_amount first_paid_at",
	"network_activity_daily":        "merchant_id psp_id rail network currency day_at sales sales_amount refunds refund_amount chargebacks chargeback_amount fraud_chargebacks fraud_chargeback_amount fraud_reports fraud_report_amount",
	"balance_watches":               "merchant_id customer_id currency next_check_at depletes_at low_notified_at depleted_at updated_at funded_at",
	"ledger_type_totals":            "merchant_id book currency account_type psp_id bank_account_id credits_posted debits_posted",
	"ledger_daily":                  "merchant_id book currency account_type bucket_at transfer_type psp_id bank_account_id product_id credits debits",
	"provider_listed_rebills":       "merchant_id psp_id transaction_key subscription_key amount listed_at",
	"provider_catalog_objects":      "merchant_id psp_id kind ref product_ref name active deleted_at amount currency billing_interval_hours billing_interval_months observed_at observed_via created_at updated_at",
	"parked_provider_subscriptions": "merchant_id id psp_id rail subscription_ref reason price_ref customer_ref import_owned evidence parked_at last_seen_at released_at released_by",
}

// Omitted columns are either reconstructed by PostgreSQL, deployment
// credential watermarks, or explicitly excluded raw/operational
// data. A new unclassified column fails closed even when currently empty.
var omittedColumns = map[string]string{
	// A customer's own sign-in is evidence about the person, and an archive is
	// the merchant's to edit: the customer signs in again at the destination.
	"customers": "signed_in_at",
	// How many transactions a daily read answered is the source's own read;
	// the destination's first daily read counts its own. page is an
	// interrupted bulk verification's cursor: its rows stay at the source.
	"psp_refresh_watermarks": "rows_read page",
	// Canonical price IDs are reconstructed from immutable keys and revision.
	"prices": "public_id",
	// Credential evidence belongs to the source deployment's configuration;
	// the destination validates and fingerprints its own.
	// live is generated from environment.
	"psps": "credentials_validated_at webhook_endpoint_id webhook_digest credential_fingerprint credential_duplicate_at live",
	// unverified_reason is our read evidence: the restored row awaits its
	// provider until the destination reads it.
	"subscriptions":    "destructive_run_class lifecycle_rev row_version rail_subscription_key unverified_reason",
	"payments":         "destructive_run_class",
	"invoice_attempts": "destructive_run_class",
	"product_access":   "destructive_run_class",
	"maintenance_runs": "run_class coverage affected note summary inventory_manifest inventory_total_rows",
	// The breaker's sent attempt: the destination's breaker counts its own.
	// An approval is the source operator's: the destination's approves anew.
	"provider_intents": "destructive_run_class destructive_action_id sent_attempt approved_at approved_by",
	"price_migrations": "destructive_action_id",
	// Derived from the lines: a restored open invoice is not found by it.
	"invoices": "lines_digest",
	// When time alone next changes a customer's delinquency: restore schedules
	// every customer again.
	"customer_delinquency": "next_evaluation_at",
	// When a usage account is next checked: restore schedules it again.
	"money_settings": "usage_due_at",
	// The lines the last look stored: a restored watch looks at each change
	// until its next look stores them again.
	"balance_watches": "low_line_amount floor_amount look_each_change",
}

// derivedColumns are omitted columns a restored row still states, set as
// their writers set them (derive).
var derivedColumns = map[string]string{
	"prices":        "public_id",
	"subscriptions": "unverified_reason",
}

func checkSchema(ctx context.Context, tx pgx.Tx) error {
	known := map[string]bool{}
	archived := map[string]bool{}
	for _, p := range contract.Profiles {
		known[p.Name] = true
		archived[p.Name] = true
	}
	for t := range excludedTables {
		known[t] = true
	}
	rows, err := tx.Query(ctx, `SELECT c.relname,a.attname IS NOT NULL FROM pg_class c LEFT JOIN pg_attribute a ON a.attrelid=c.oid AND a.attname='merchant_id' AND NOT a.attisdropped
		WHERE c.relnamespace=(SELECT relnamespace FROM pg_class WHERE oid='billing.merchants'::regclass) AND c.relkind IN ('r','p') AND c.relname=ANY($1) ORDER BY c.relname`, ownedTables)
	if err != nil {
		return err
	}
	found := map[string]bool{}
	for rows.Next() {
		var name string
		var scoped bool
		if err := rows.Scan(&name, &scoped); err != nil {
			rows.Close()
			return err
		}
		if archived[name] && !scoped {
			rows.Close()
			return &Error{Code: "unsupported_state", Table: name, Err: fmt.Errorf("archive table lacks explicit merchant_id")}
		}
		if !known[name] {
			rows.Close()
			return &Error{Code: "unsupported_state", Table: name, Err: fmt.Errorf("unclassified merchant table")}
		}
		found[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range contract.Profiles {
		if !found[p.Name] {
			return &Error{Code: "unsupported_state", Table: p.Name, Err: fmt.Errorf("required archive table absent")}
		}
	}
	return checkColumns(ctx, tx)
}

// SchemaColumn is a column of an owned table as the schema states it: its
// format_type spelling, and whether a row must state it (NOT NULL with no
// default, generation or identity).
type SchemaColumn struct {
	Name, Type string
	Required   bool
}

// ColumnTables are the tables with column decisions: the archived profiles,
// then the excluded tables.
func ColumnTables() []string {
	tables := make([]string, 0, len(contract.Profiles)+len(excludedColumns))
	for _, p := range contract.Profiles {
		tables = append(tables, p.Name)
	}
	return append(tables, slices.Sorted(maps.Keys(excludedColumns))...)
}

// CheckColumns refuses a column of table with no decision, a decided column
// the table lacks or whose type changed, and a required column the archive
// neither carries nor derives. A new column fails closed even when empty.
func CheckColumns(table string, columns []SchemaColumn) error {
	wanted := map[string]string{} // an excluded table's columns take any type
	if i := slices.IndexFunc(contract.Profiles, func(p contract.Profile) bool { return p.Name == table }); i >= 0 {
		for _, c := range contract.Profiles[i].Columns {
			wanted[c.Name] = c.Type
		}
	}
	for _, name := range strings.Fields(excludedColumns[table]) {
		wanted[name] = ""
	}
	omitted, derived := strings.Fields(omittedColumns[table]), strings.Fields(derivedColumns[table])
	refuse := func(format string, name string) error {
		return &Error{Code: "unsupported_state", Table: table, Err: fmt.Errorf(format, name)}
	}
	for _, c := range columns {
		typ, decided := wanted[c.Name]
		switch {
		case decided && typ != "" && typ != c.Type:
			return refuse("column type changed: %s", c.Name)
		case decided:
			delete(wanted, c.Name)
		case !slices.Contains(omitted, c.Name):
			return refuse("unclassified column: %s", c.Name)
		case c.Required && !slices.Contains(derived, c.Name):
			return refuse("required column neither archived nor derived: %s", c.Name)
		}
	}
	if len(wanted) > 0 {
		return refuse("required archive column missing: %s", slices.Sorted(maps.Keys(wanted))[0])
	}
	return nil
}

func checkColumns(ctx context.Context, tx pgx.Tx) error {
	for _, table := range ColumnTables() {
		rows, err := tx.Query(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod),
			a.attnotnull AND NOT a.atthasdef AND a.attidentity = '' FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid
			WHERE c.relname=$1 AND c.relnamespace=(SELECT relnamespace FROM pg_class WHERE oid='billing.merchants'::regclass) AND a.attnum>0 AND NOT a.attisdropped
			ORDER BY a.attnum`, table)
		if err != nil {
			return err
		}
		columns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SchemaColumn, error) {
			var c SchemaColumn
			return c, r.Scan(&c.Name, &c.Type, &c.Required)
		})
		if err != nil {
			return err
		}
		if err := CheckColumns(table, columns); err != nil {
			return err
		}
	}
	return nil
}

func refuseQuery(table, predicate string) string {
	return "SELECT count(*) FROM billing." + table + " WHERE merchant_id=$1 AND (" + predicate + ")"
}

func refuseRows(ctx context.Context, tx pgx.Tx, id billing.MerchantID, table, predicate string) error {
	return refuseRowsAs(ctx, tx, id, "unsupported_state", table, predicate)
}

func refuseRowsAs(ctx context.Context, tx pgx.Tx, id billing.MerchantID, code, table, predicate string) error {
	var count int64
	if err := tx.QueryRow(ctx, refuseQuery(table, predicate), id.UUID()).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return &Error{Code: code, Table: table, Count: count}
	}
	return nil
}

// rowCheck refuses the archive when any of the merchant's rows match.
type rowCheck struct{ table, predicate string }

// preflightChecks are states the archive cannot carry.
var preflightChecks = []rowCheck{
	{"destructive_run_before_images", "true"},
	{"invoice_attempts", "status NOT IN ('succeeded','failed','expired','canceled')"},
	// A request still running under a live claim has an outcome the archive
	// would miss; settled, failed and lapsed claims are not moved (#1099).
	{"idempotency_keys", "status='processing' AND lease_expires_at > now()"},
	// Money awaiting a transfer, or received and not yet refunded or
	// resolved, stays with the deployment that watches the chain (#1086).
	{"solana_pay_references", "status='pending'"},
	{"solana_pay_receipts", "review_reason IS NOT NULL AND disposition <> 'duplicate' AND resolved_at IS NULL"},
	// A Solana pull scheduled ahead and never attempted moves with its
	// subscription; restore queues its wake.
	{"provider_intents", "status IN ('pending','in_flight','unknown_needs_verify','failed_retryable') AND NOT (intent_type='solana_pull' AND status='pending' AND attempts=0 AND result_evidence IS NULL)"},
	{"payments", "status='pending'"},
	// A live gate lease's in-flight report sets capacity aside the archive
	// would drop.
	{"leases", fmt.Sprintf("closed_at IS NULL AND last_sync_at > now() - make_interval(secs => %d)", int(limits.LeaseLifetime/time.Second))},
	{"webhook_events", "completed_at IS NULL"},
	{"maintenance_runs", "status='running' OR kind NOT IN ('billing_restore','prune','approval','merchant_purge')"},
	{"maintenance_runs", "kind IN ('prune','approval','merchant_purge') AND (coverage IS NOT NULL OR affected IS NOT NULL OR summary IS NOT NULL OR inventory_manifest IS NOT NULL OR inventory_total_rows IS NOT NULL)"},
}

func preflight(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	if err := destructiveArchiveBarrier(ctx, tx, id, nil); err != nil {
		return err
	}
	for _, c := range preflightChecks {
		if err := refuseRows(ctx, tx, id, c.table, c.predicate); err != nil {
			return err
		}
	}
	return validateReferences(ctx, tx, id)
}

// registryCurrencies is OpenRails' registry as an SQL array: every other code
// a balance or credit grant names is a merchant's unit.
var registryCurrencies = func() string {
	codes := make([]string, 0, len(moneyutil.CurrencyCodes()))
	for _, code := range moneyutil.CurrencyCodes() {
		codes = append(codes, "'"+code+"'")
	}
	return "ARRAY[" + strings.Join(codes, ",") + "]::text[]"
}()

// referenceChecks: the ledger intentionally has no control-plane FKs. Archive
// restoration still refuses missing/cross-customer retained business references.
var referenceChecks = []rowCheck{
	// Current available prices obey the same product/price contract as ordinary
	// catalog writes; incompatible archived history remains portable.
	// A pack of a merchant's unit sells in any registry currency; no credit
	// product sells in a unit.
	{"prices", `NOT archived AND EXISTS (SELECT 1 FROM billing.products pr
   WHERE pr.merchant_id=$1 AND pr.id=prices.product_id AND NOT pr.archived AND (
    (prices.customer_amount IS NOT NULL AND (pr.credit_grant IS NULL OR NOT COALESCE((pr.credit_grant->>'from_payment')::boolean,false)))
    OR (pr.credit_grant IS NOT NULL AND (
       (prices.currency IS DISTINCT FROM pr.credit_grant->>'currency' AND pr.credit_grant->>'currency' = ANY(` + registryCurrencies + `))
       OR prices.currency <> ALL(` + registryCurrencies + `)
       OR (prices.customer_amount IS NULL AND prices.amount<=0)))))`},

	// A native lot retains its payment's accepted promise. The product's current
	// benefit is deliberately irrelevant to previously purchased credit.
	{"payments", `credit_grant_snapshot IS NOT NULL AND status='succeeded' AND NOT EXISTS (
  SELECT 1 FROM billing.credit_grants g JOIN billing.invoice_lines l ON l.merchant_id=$1 AND l.invoice_id=payments.invoice_id AND l.product_id=g.product_id
  WHERE g.merchant_id=$1 AND g.payment_id=payments.id AND g.source_id=payments.id::text
    AND g.customer_id=payments.customer_id AND g.product_id=l.product_id
    AND g.unit=payments.credit_grant_snapshot->>'currency' AND g.units=(payments.credit_grant_snapshot->>'amount')::bigint
    AND g.paid_amount=payments.amount AND g.paid_currency=payments.currency AND payments.amount>0
    AND g.starts_at=(payments.credit_grant_snapshot->>'starts_at')::timestamptz
    AND g.expires_at=(payments.credit_grant_snapshot->>'expires_at')::timestamptz)`},
	// An invoice's lot keeps its line's promise instead: the frozen benefit per
	// unit, and the line's amount as what was paid for it.
	{"credit_grants", `payment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=credit_grants.payment_id
    AND p.status='succeeded' AND p.customer_id=credit_grants.customer_id AND p.currency=credit_grants.paid_currency
    AND ((p.credit_grant_snapshot IS NOT NULL
        AND (p.credit_grant_snapshot->>'amount')::bigint=credit_grants.units
        AND p.amount=credit_grants.paid_amount)
      OR EXISTS (SELECT 1 FROM billing.invoice_lines l WHERE l.merchant_id=$1 AND l.invoice_id=p.invoice_id
        AND l.product_id=credit_grants.product_id AND l.credit_grant IS NOT NULL
        AND (l.credit_grant->>'amount')::bigint*COALESCE(l.quantity,1)=credit_grants.units
        AND l.amount=credit_grants.paid_amount)))`},

	{"provider_intents", `intent_type='nmi_vault_delete' AND status='succeeded' AND EXISTS(SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1 AND
          (m.id::text=(CASE WHEN provider_intents.intent_type='initial_membership' THEN provider_intents.payload->'terms'->>'payment_method_id' ELSE provider_intents.payload->>'payment_method_id' END) OR
           (m.custodian='psp' AND m.psp_id=provider_intents.psp_id AND m.rail_customer_ref=provider_intents.payload->>'rail_customer_ref' AND
            NOT COALESCE(m.park_reason LIKE 'removed:%',false) AND
            (provider_intents.payload->>'billing_entry_only' IS DISTINCT FROM 'true' OR m.rail_method_ref=provider_intents.payload->>'rail_method_ref')))
          AND NOT (m.id::text=provider_intents.payload->>'payment_method_id'
            AND m.customer_id::text=provider_intents.payload->>'user_id'
            AND m.custodian='psp' AND m.rail='nmi' AND m.psp_id=provider_intents.psp_id
            AND COALESCE(m.rail_customer_ref,'')=COALESCE(provider_intents.payload->>'rail_customer_ref','')
            AND COALESCE(m.rail_method_ref,'')=COALESCE(provider_intents.payload->>'rail_method_ref','')
            AND m.status IN ('removed','closed','replaced')
            AND m.park_reason IS NOT DISTINCT FROM ('removed:' || provider_intents.id::text)))`},
	{"provider_intents", `intent_type='platform_method_delete' AND NOT EXISTS (
 SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1
 AND m.id::text=provider_intents.payload->>'payment_method_id'
 AND m.customer_id::text=provider_intents.payload->>'customer_id'
 AND m.custodian='platform' AND m.custodian_id=provider_intents.custodian_id
 AND m.rail_method_ref=provider_intents.payload->'instrument'->>'rail_method_ref'
 AND m.park_reason IN ('delete:' || provider_intents.id::text, 'removed:' || provider_intents.id::text)
 AND m.status IN ('removed','closed','replaced'))`},
	{"provider_intents", `intent_type='hyperswitch_method_delete' AND
          (NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id::text=provider_intents.payload->>'customer_id') OR
           EXISTS(SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1 AND
             (m.id::text=(CASE WHEN provider_intents.intent_type='initial_membership' THEN provider_intents.payload->'terms'->>'payment_method_id' ELSE provider_intents.payload->>'payment_method_id' END) OR
              (provider_intents.payload->>'detach_only'='false' AND m.custodian_id=provider_intents.custodian_id AND m.rail_method_ref=provider_intents.payload->'instrument'->>'rail_method_ref'))
             AND NOT (m.id::text=provider_intents.payload->>'payment_method_id'
               AND m.customer_id::text=provider_intents.payload->>'customer_id'
               AND m.custodian='hyperswitch' AND m.custodian_id=provider_intents.custodian_id
               AND m.rail_method_ref=provider_intents.payload->'instrument'->>'rail_method_ref'
               AND m.rail_customer_ref=provider_intents.payload->'instrument'->>'rail_customer_ref'
               AND m.status IN ('removed','closed','replaced')
               AND m.park_reason IS NOT DISTINCT FROM ('removed:' || provider_intents.id::text))))`},
	// A general-ledger leg of an invoice in a merchant's unit is in the paid
	// currency of a lot that paid it: of the lot it names (a spend, a
	// reversal's share), else of one that paid its line (a recognition).
	{"ledger_transfers", `(customer_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id=ledger_transfers.customer_id))
	 OR (credit_grant_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.credit_grants g
   WHERE g.merchant_id=$1 AND g.id=ledger_transfers.credit_grant_id AND (
     g.customer_id=ledger_transfers.customer_id OR (
       ledger_transfers.customer_id IS NULL AND g.paid_amount IS NOT NULL
       AND ledger_transfers.transfer_type='credit_refund_funding'
       AND NOT EXISTS(SELECT 1 FROM billing.ledger_accounts a WHERE a.merchant_id=$1
         AND a.id IN (ledger_transfers.debit_account_id,ledger_transfers.credit_account_id) AND a.customer_id IS NOT NULL)))))
	 OR (invoice_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=ledger_transfers.invoice_id AND o.customer_id=ledger_transfers.customer_id
	   AND (o.currency=ledger_transfers.currency
	     OR ledger_transfers.book='general' AND o.currency <> ALL(` + registryCurrencies + `)
	       AND (ledger_transfers.credit_grant_id IS NOT NULL AND EXISTS(SELECT 1 FROM billing.credit_grants g
	           JOIN billing.ledger_transfers s ON s.merchant_id=g.merchant_id AND s.credit_grant_id=g.id
	           WHERE g.merchant_id=$1 AND g.id=ledger_transfers.credit_grant_id AND g.paid_currency=ledger_transfers.currency AND s.book='units' AND s.invoice_id=o.id)
	         OR ledger_transfers.credit_grant_id IS NULL AND EXISTS(SELECT 1 FROM billing.ledger_transfers s
	           JOIN billing.credit_grants g ON g.merchant_id=s.merchant_id AND g.id=s.credit_grant_id
	           WHERE s.merchant_id=$1 AND s.source='order_line' AND s.source_id=ledger_transfers.invoice_line_id::text AND s.book='units'
	             AND g.paid_currency=ledger_transfers.currency)))))
	 OR (invoice_line_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.invoice_lines l WHERE l.merchant_id=$1 AND l.id=ledger_transfers.invoice_line_id AND l.invoice_id=ledger_transfers.invoice_id))
	 OR (product_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.products p WHERE p.merchant_id=$1 AND p.id=ledger_transfers.product_id))
	 OR (revenue_schedule_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.revenue_schedules s WHERE s.merchant_id=$1 AND s.id=ledger_transfers.revenue_schedule_id
	     AND s.invoice_line_id=ledger_transfers.invoice_line_id AND s.customer_id=ledger_transfers.customer_id AND s.currency=ledger_transfers.currency))`},
	// Restore preserves historical denormalized tiers, but a live subscription
	// must still agree with its product, as required by the ordinary tier
	// derivation and product-update guards. Include remaining paid access.
	{"subscriptions", `deleted_at IS NULL
	 AND (status IN ('active','pending','past_due','unknown') OR COALESCE(current_period_ends_at,ended_at)>now())
	 AND EXISTS(SELECT 1 FROM billing.products p WHERE p.merchant_id=$1 AND p.id=subscriptions.product_id AND p.tier_group IS DISTINCT FROM subscriptions.tier_group)`},
	{"usage_pending", `NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id=usage_pending.customer_id)`},
	{"usage_totals", `NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id=usage_totals.customer_id)
	 OR NOT EXISTS(SELECT 1 FROM billing.usage_card_prints p WHERE p.merchant_id=$1 AND p.print=usage_totals.print)`},
	{"usage_receipts", `NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id=usage_receipts.customer_id)`},
	{"ledger_transfers", `source_id LIKE 'order_collection:%' AND
	 (source<>'invoice_charge' OR operation<>'invoice_payment' OR transfer_type<>'owed_payment' OR
	 NOT EXISTS(SELECT 1 FROM billing.payments a WHERE a.merchant_id=$1
	 AND a.ledger_transfer_id=ledger_transfers.id
	 AND a.customer_id=ledger_transfers.customer_id AND a.invoice_id=ledger_transfers.invoice_id
	 AND a.currency=ledger_transfers.currency AND a.status='succeeded'))`},
	{"provider_intents", `(subscription_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id=$1 AND s.id=provider_intents.subscription_id))
	 OR (payment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=provider_intents.payment_id))
	 OR (price_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.prices p WHERE p.merchant_id=$1 AND p.id=provider_intents.price_id))`},
}

func validateReferences(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	if err := validateProviderBillReferences(ctx, tx, id); err != nil {
		return err
	}
	if err := validateSubscriptionCollectionReferences(ctx, tx, id); err != nil {
		return err
	}
	if err := validateInitialEnrollmentReferences(ctx, tx, id); err != nil {
		return err
	}
	if err := validateSaleReferences(ctx, tx, id); err != nil {
		return err
	}
	// Stored platform cards require a custody export. Erased cards retain their billing history.
	if err := refuseRowsAs(ctx, tx, id, "platform_cards", "payment_methods", `custodian='platform' AND status<>'removed' AND NOT (
 status IN ('closed','replaced') AND EXISTS (
 SELECT 1 FROM billing.provider_intents d WHERE d.merchant_id=payment_methods.merchant_id
 AND d.idempotency_key IN ('platform_method_delete:' || payment_methods.id::text, 'manual:platform_method_delete:' || payment_methods.id::text)
 AND d.intent_type='platform_method_delete' AND d.status='succeeded'
 AND payment_methods.park_reason IN ('delete:' || d.id::text, 'removed:' || d.id::text)))`); err != nil {
		return err
	}
	cardCaptureInvalid, err := gen.New(tx).CountInvalidPaymentMethodCaptureReferences(ctx, id.UUID())
	if err != nil {
		return err
	}
	if cardCaptureInvalid != 0 {
		return &Error{Code: "unsupported_state", Table: "payment_methods", Count: cardCaptureInvalid}
	}

	for _, c := range referenceChecks {
		if err := refuseRows(ctx, tx, id, c.table, c.predicate); err != nil {
			return err
		}
	}
	var after *uuid.UUID
	for {
		rows, err := gen.New(tx).ListInvoiceCollectionsForArchive(ctx, gen.ListInvoiceCollectionsForArchiveParams{MerchantID: id.UUID(), AfterID: after, PageSize: 256})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if !invoiceCollectionCanonical(row) {
				return &Error{Code: "unsupported_state", Table: "payments", Err: fmt.Errorf("invoice collection %s does not name its canonical payment", row.BillingProviderIntent.ID)}
			}
		}
		next := rows[len(rows)-1].BillingProviderIntent.ID
		after = &next
	}
}

// invoiceCollectionCanonical reports whether a terminal invoice collection and
// the payment its payload names agree: a settled one wrote exactly its
// receipt's payment and owed-payment transfer, any other wrote none.
func invoiceCollectionCanonical(row gen.ListInvoiceCollectionsForArchiveRow) bool {
	operation := row.BillingProviderIntent
	p, err := intents.DecodeInvoiceCollectionPayload(operation)
	if err != nil {
		return false
	}
	origin := p.Initiator == charge.InitiatorCustomer || operation.Origin == string(intents.OriginAdmin) && intents.InvoiceCollectionRetryKeyValid(p.InvoiceID, operation.IdempotencyKey) ||
		p.Initiator == charge.InitiatorMerchant && operation.Origin == string(intents.OriginSystem)
	receipt, collected, receiptErr := intents.LoadCollectedReceipt(operation)
	charged, amountErr := moneyutil.RailMinorToNative(p.Currency, p.AmountMinor)
	if !origin || receiptErr != nil || amountErr != nil {
		return false
	}
	if operation.Status != intents.StatusSucceeded {
		return row.PaymentID == nil && !collected
	}
	return collected && row.PaymentID != nil && *row.PaymentID == p.PaymentID && row.PaymentCustomerID != nil && *row.PaymentCustomerID == p.CustomerID &&
		row.PaymentInvoiceID != nil && *row.PaymentInvoiceID == p.InvoiceID && row.PaymentPspID != nil && *row.PaymentPspID == p.Instrument.PSPID &&
		row.PaymentRail != nil && *row.PaymentRail == p.Rail && row.PaymentTransactionID != nil && *row.PaymentTransactionID == receipt.TransactionID() &&
		row.PaymentAmount != nil && *row.PaymentAmount == charged && row.PaymentCurrency != nil && *row.PaymentCurrency == p.Currency &&
		row.PaymentStatus != nil && *row.PaymentStatus == "succeeded" && row.LedgerMatches && row.LedgerAmount != nil && *row.LedgerAmount == p.Amount
}

// archiveUndoWindow is how long a restore waits after a prune or approval
// run that can still be undone.
const archiveUndoWindow = 24 * time.Hour

// destructiveArchiveBarrier refuses moving a merchant's book while a
// destructive action may still take effect or an incident it would escape is
// open; deployment admission and hold history never travel with it. A restore
// (undoSince set) also waits for a run that can still be undone and ran after
// undoSince.
func destructiveArchiveBarrier(ctx context.Context, tx pgx.Tx, id billing.MerchantID, undoSince *time.Time) error {
	table, err := gen.New(tx).DestructiveArchiveBarrier(ctx, gen.DestructiveArchiveBarrierParams{MerchantID: id.UUID(), UndoSince: undoSince})
	if err != nil {
		return err
	}
	if table != "" {
		return &Error{Code: "unsupported_state", Table: table, Count: 1}
	}
	return nil
}
