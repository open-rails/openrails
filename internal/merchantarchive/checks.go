package merchantarchive

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// refuseFuturePayments refuses a restored payment dated more than
// payments.FutureSkew after now, as a payment's write does.
func refuseFuturePayments(ctx context.Context, tx pgx.Tx, id billing.MerchantID, now time.Time) error {
	var count int64
	if err := tx.QueryRow(ctx, refuseQuery("payments", "occurred_at > $2::timestamptz"), id.UUID(), now.Add(payments.FutureSkew)).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return &Error{Code: "integrity", Table: "payments", Count: count}
	}
	return nil
}

func refuseQuery(table, predicate string) string {
	return "SELECT count(*) FROM billing." + table + " WHERE merchant_id=$1 AND (" + predicate + ")"
}

func sqlKindList(kinds []string) string {
	if len(kinds) == 0 {
		return "''"
	}
	quoted := make([]string, len(kinds))
	for i, k := range kinds {
		quoted[i] = "'" + strings.ReplaceAll(k, "'", "''") + "'"
	}
	return strings.Join(quoted, ",")
}

// refuseRows refuses the archive when any of the merchant's rows match
// predicate, which reads the merchant as $1 and args from $2.
func refuseRows(ctx context.Context, tx pgx.Tx, id billing.MerchantID, table, predicate string, args ...any) error {
	return refuseRowsAs(ctx, tx, id, "unsupported_state", table, predicate, args...)
}

func refuseRowsAs(ctx context.Context, tx pgx.Tx, id billing.MerchantID, code, table, predicate string, args ...any) error {
	var count int64
	if err := tx.QueryRow(ctx, refuseQuery(table, predicate), append([]any{id.UUID()}, args...)...).Scan(&count); err != nil {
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
	// A request still running under a live claim has an outcome the archive
	// would miss; settled, failed and lapsed claims are not moved.
	{"idempotency_keys", "status='processing' AND lease_expires_at > now()"},
	// Solana Pay money received and not credited, until a person settles it,
	// stays with the deployment that watches the chain; money awaited is a
	// waiting collection (below).
	{"incident_items", "cleared_at IS NULL AND type = 'ledger.unbooked' AND key LIKE 'solana-pay:%'"},
	// A Solana pull scheduled ahead and never attempted moves with its
	// subscription; restore queues its wake.
	{"actions", "status IN ('pending','in_flight','unknown_needs_verify','failed_retryable') AND NOT (intent_type='solana_pull' AND status='pending' AND attempts=0 AND result_evidence IS NULL)"},
	{"payment_collections", "status = 'requires_action'"},
	{"payments", "status='pending'"},
	{"usage_backfill_jobs", "status IN ('queued','running')"},
	// A provider fact kept for its cause (an orphan) is no read's to restore:
	// the archive refuses until its cause is fixed or a person discards it.
	{"incident_items", "cleared_at IS NULL AND type = ANY(" + orphanTypes + ")"},
}

// orphanTypes are the kept provider facts' incident types as an SQL array.
var orphanTypes = func() string {
	types := make([]string, 0, len(blocks.OrphanIncidentTypes()))
	for _, t := range blocks.OrphanIncidentTypes() {
		types = append(types, "'"+t+"'")
	}
	return "ARRAY[" + strings.Join(types, ",") + "]::text[]"
}()

// restoredStateChecks refuse unsettled rows that an archive is never allowed
// to carry into a destination.
var restoredStateChecks = []rowCheck{
	{"payments", "status='pending'"},
	{"actions", "status IN ('pending','in_flight','unknown_needs_verify','failed_retryable') AND NOT (intent_type='solana_pull' AND status='pending' AND attempts=0 AND result_evidence IS NULL)"},
	{"payment_collections", "status = 'requires_action'"},
	{"usage_backfill_jobs", "status IN ('queued','running')"},
}

func validateRestoredState(ctx context.Context, tx pgx.Tx, id billing.MerchantID, env billing.MerchantEnvironment) error {
	for _, c := range restoredStateChecks {
		if err := refuseRows(ctx, tx, id, c.table, c.predicate); err != nil {
			return err
		}
	}
	return validateRestoredPSPEnvironments(ctx, tx, id, env)
}

func validateRestoredPSPEnvironments(ctx context.Context, tx pgx.Tx, id billing.MerchantID, env billing.MerchantEnvironment) error {
	rows, err := tx.Query(ctx, "SELECT rail, environment FROM billing.psps WHERE merchant_id = $1", id.UUID())
	if err != nil {
		return err
	}
	defer rows.Close()
	var bad int64
	var firstErr error
	for rows.Next() {
		var rail, pspEnv string
		if err := rows.Scan(&rail, &pspEnv); err != nil {
			return err
		}
		if err := config.ValidatePSPMerchantEnvironment(env, rail, pspEnv); err != nil {
			bad++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if bad > 0 {
		return &Error{Code: "invalid_artifact", Table: "psps", Count: bad, Err: firstErr}
	}
	return nil
}

// preflight refuses what the archive cannot carry as of now, the business
// clock's instant.
func preflight(ctx context.Context, tx pgx.Tx, id billing.MerchantID, now time.Time) error {
	if err := destructiveArchiveBarrier(ctx, tx, id); err != nil {
		return err
	}
	for _, c := range preflightChecks {
		if err := refuseRows(ctx, tx, id, c.table, c.predicate); err != nil {
			return err
		}
	}
	// A live usage stream's holds claim capacity the archive would drop.
	if err := refuseRows(ctx, tx, id, "usage_streams", "closed_at IS NULL AND last_sync_at > $2::timestamptz", now.Add(-allowances.StreamLifetime)); err != nil {
		return err
	}
	if err := validateRetainedOperations(ctx, tx, id, "unsupported_state"); err != nil {
		return err
	}
	return validateReferences(ctx, tx, id, now)
}

// registryCurrencies is OpenRails' registry as an SQL array: every other code
// a balance or wallet grant names is a merchant's unit.
var registryCurrencies = func() string {
	codes := make([]string, 0, len(moneyutil.CurrencyCodes()))
	for _, code := range moneyutil.CurrencyCodes() {
		codes = append(codes, "'"+code+"'")
	}
	return "ARRAY[" + strings.Join(codes, ",") + "]::text[]"
}()

// referenceChecks: archive restoration refuses missing or cross-customer
// retained business references the foreign keys do not cover.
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

	{"checkout_sessions", `status = 'complete' AND NOT EXISTS (
  SELECT 1 FROM billing.invoices i WHERE i.merchant_id=$1 AND i.id=checkout_sessions.invoice_id
    AND i.customer_id=checkout_sessions.customer_id AND i.checkout_session_id=checkout_sessions.id
    AND i.origin='checkout' AND i.status='paid' AND i.total=checkout_sessions.total
    AND i.currency=checkout_sessions.currency AND i.payment_id IS NOT DISTINCT FROM checkout_sessions.payment_id)`},
	{"invoices", `origin = 'checkout' AND NOT EXISTS (
  SELECT 1 FROM billing.checkout_sessions cs WHERE cs.merchant_id=$1 AND cs.id=invoices.checkout_session_id
    AND cs.customer_id=invoices.customer_id AND cs.invoice_id=invoices.id AND cs.status='complete')`},
	// An expired session that money reached late names the payment it holds.
	{"checkout_sessions", `status = 'expired' AND payment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=checkout_sessions.payment_id
    AND p.customer_id=checkout_sessions.customer_id AND p.checkout_session_id=checkout_sessions.id
    AND p.currency=checkout_sessions.currency AND p.reversal_kind IS NULL)`},
	// A payment and its reversals belong to one payable, in its currency: an
	// invoice, or the expired session holding money that came late.
	{"payments", `num_nonnulls(invoice_id, checkout_session_id) <> 1
 OR (invoice_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=payments.invoice_id
    AND o.customer_id=payments.customer_id AND o.currency=payments.currency))
 OR (checkout_session_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.checkout_sessions cs WHERE cs.merchant_id=$1 AND cs.id=payments.checkout_session_id
    AND cs.customer_id=payments.customer_id AND cs.currency=payments.currency
    AND cs.status='expired' AND cs.payment_id IS NOT NULL))
 OR (refunded_payment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=payments.refunded_payment_id
    AND p.customer_id=payments.customer_id AND p.currency=payments.currency
    AND p.invoice_id IS NOT DISTINCT FROM payments.invoice_id
    AND p.checkout_session_id IS NOT DISTINCT FROM payments.checkout_session_id))
 OR (chargeback_payment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.payments cb WHERE cb.merchant_id=$1 AND cb.id=payments.chargeback_payment_id
    AND cb.customer_id=payments.customer_id AND cb.currency=payments.currency AND cb.psp_id=payments.psp_id
    AND cb.refunded_payment_id=payments.refunded_payment_id AND cb.status='succeeded' AND cb.reversal_kind='chargeback'
    AND -cb.amount >= (SELECT COALESCE(sum(cr.amount), 0) FROM billing.payments cr
      WHERE cr.merchant_id=cb.merchant_id AND cr.chargeback_payment_id=cb.id
        AND cr.status='succeeded' AND cr.deleted_at IS NULL)))`},

	// A bought grant keeps its invoice line's promise: the frozen benefit per
	// unit, and the line's amount as what was paid for it.
	{"credit_grants", `payment_id IS NOT NULL AND funding_source IN ('purchase', 'recurring') AND NOT EXISTS (
  SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=credit_grants.payment_id
    AND p.reversal_kind IS NULL AND p.customer_id=credit_grants.customer_id AND p.currency=credit_grants.paid_currency
    AND EXISTS (SELECT 1 FROM billing.invoice_lines l WHERE l.merchant_id=$1 AND l.invoice_id=p.invoice_id
        AND l.product_id=credit_grants.product_id AND l.credit_grant IS NOT NULL
        AND (l.credit_grant->>'amount')::bigint*COALESCE(l.quantity,1)=credit_grants.amount
        AND (l.amount - l.discount_amount - l.tax_inclusive_amount)=credit_grants.paid_amount))`},

	{"actions", `intent_type='method_delete' AND rail='nmi' AND status='succeeded' AND EXISTS(SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1 AND
          (m.id::text=(CASE WHEN actions.intent_type='initial_membership' THEN actions.payload->'terms'->>'payment_method_id' ELSE actions.payload->>'payment_method_id' END) OR
           (m.custodian='nmi' AND m.psp_id=actions.psp_id AND m.rail_customer_ref=actions.payload->>'rail_customer_ref' AND
            m.erased_at IS NULL AND
            (actions.payload->>'billing_entry_only' IS DISTINCT FROM 'true' OR m.rail_method_ref=actions.payload->>'rail_method_ref')))
          AND NOT (m.id::text=actions.payload->>'payment_method_id'
            AND m.customer_id::text=actions.payload->>'user_id'
            AND m.custodian='nmi' AND m.psp_id=actions.psp_id
            AND COALESCE(m.rail_customer_ref,'')=COALESCE(actions.payload->>'rail_customer_ref','')
            AND COALESCE(m.rail_method_ref,'')=COALESCE(actions.payload->>'rail_method_ref','')
            AND m.status IN ('removed','closed','replaced')
            AND actions.idempotency_key = 'payment_method_delete:' || m.id::text))`},
	// A removal that ran names the card it removed; one set aside, expired or
	// refused removed nothing.
	{"actions", fmt.Sprintf(`intent_type='method_delete' AND rail IN (%s) AND status='succeeded' AND NOT EXISTS (
 SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1
 AND m.id::text=actions.payload->>'payment_method_id'
 AND m.customer_id::text=actions.payload->>'customer_id'
 AND m.custodian=actions.rail AND m.card_vault_id=actions.card_vault_id
 AND m.rail_method_ref=actions.payload->'instrument'->>'rail_method_ref'
 AND actions.idempotency_key = 'payment_method_delete:' || m.id::text
 AND m.status IN ('removed','closed','replaced'))`, sqlKindList(custodians.KindsByCaptureMode(custodians.CaptureTokenIntent)))},
	{"actions", fmt.Sprintf(`intent_type='method_delete' AND rail IN (%s) AND status='succeeded' AND
          (NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id::text=actions.payload->>'customer_id') OR
           EXISTS(SELECT 1 FROM billing.payment_methods m WHERE m.merchant_id=$1 AND
             (m.id::text=(CASE WHEN actions.intent_type='initial_membership' THEN actions.payload->'terms'->>'payment_method_id' ELSE actions.payload->>'payment_method_id' END) OR
              (actions.payload->>'detach_only'='false' AND m.card_vault_id=actions.card_vault_id AND m.rail_method_ref=actions.payload->'instrument'->>'rail_method_ref'))
             AND NOT (m.id::text=actions.payload->>'payment_method_id'
               AND m.customer_id::text=actions.payload->>'customer_id'
               AND m.custodian=actions.rail AND m.card_vault_id=actions.card_vault_id
               AND m.rail_method_ref=actions.payload->'instrument'->>'rail_method_ref'
               AND m.rail_customer_ref=actions.payload->'instrument'->>'rail_customer_ref'
               AND m.status IN ('removed','closed','replaced')
               AND actions.idempotency_key = 'payment_method_delete:' || m.id::text)))`, sqlKindList(custodians.KindsByCaptureMode(custodians.CaptureSession)))},
	{"usage_totals", `NOT EXISTS(SELECT 1 FROM billing.customers c WHERE c.merchant_id=$1 AND c.id=usage_totals.customer_id)
	 OR (NOT EXISTS(SELECT 1 FROM billing.prices p WHERE p.merchant_id=$1 AND p.id=usage_totals.price_id AND p.kind='metered')
	     AND NOT EXISTS(SELECT 1 FROM billing.customer_price_overrides o WHERE o.merchant_id=$1 AND o.id=usage_totals.price_id))
	 OR (activation_id <> '00000000-0000-0000-0000-000000000000' AND NOT EXISTS(
	     SELECT 1 FROM billing.usage_price_reactivations a
	     WHERE a.merchant_id=$1 AND a.id=usage_totals.activation_id AND a.price_id=usage_totals.price_id))`},
	// A settled Solana pull is one signed transaction: the action that
	// fenced its execution is the collection of the invoice its bill records.
	{"invoices", `source_kind = 'solana_pull' AND EXISTS (
 SELECT 1 FROM billing.actions i WHERE i.merchant_id=$1 AND i.id::text=invoices.source_key AND i.result_evidence ? 'execution')
 AND NOT EXISTS (
 SELECT 1 FROM billing.actions i
 WHERE i.merchant_id=$1 AND i.id::text=invoices.source_key AND i.intent_type='solana_pull' AND i.psp_id=invoices.psp_id
 AND i.invoice_id=invoices.id AND i.collection_bound_at IS NOT NULL AND i.payment_id IS NOT NULL)`},
	{"actions", `(subscription_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id=$1 AND s.id=actions.subscription_id))
	 OR (payment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=actions.payment_id))
	 OR (payment_method_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.payment_methods pm WHERE pm.merchant_id=$1 AND pm.id=actions.payment_method_id))
	 OR (price_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.prices p WHERE p.merchant_id=$1 AND p.id=actions.price_id))
	 OR (invoice_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=actions.invoice_id))
	 OR (checkout_session_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.checkout_sessions c WHERE c.merchant_id=$1 AND c.id=actions.checkout_session_id))`},
	{"payment_collections", `(payment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=payment_collections.payment_id))
	 OR (invoice_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=payment_collections.invoice_id))
	 OR (checkout_session_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM billing.checkout_sessions c WHERE c.merchant_id=$1 AND c.id=payment_collections.checkout_session_id))`},
	// Credit notes reference a finalized invoice in the same currency, and any
	// linked refund payment or credit note line references belong to that invoice.
	{"credit_notes", `NOT EXISTS (
  SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=credit_notes.invoice_id
    AND o.customer_id=credit_notes.customer_id AND o.currency=credit_notes.currency
    AND o.status IN ('open', 'paid', 'uncollectible') AND o.number=credit_notes.invoice_number)
 OR (refund_payment_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.payments p WHERE p.merchant_id=$1 AND p.id=credit_notes.refund_payment_id
    AND p.customer_id=credit_notes.customer_id AND p.invoice_id=credit_notes.invoice_id
    AND p.currency=credit_notes.currency AND p.reversal_kind='refund'))
 OR (refund_action_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.actions a WHERE a.merchant_id=$1 AND a.id=credit_notes.refund_action_id AND a.intent_type='refund'))`},
	{"credit_note_lines", `invoice_line_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.credit_notes cn
  JOIN billing.invoice_lines il ON il.merchant_id=cn.merchant_id AND il.invoice_id=cn.invoice_id
  WHERE cn.merchant_id=$1 AND cn.id=credit_note_lines.credit_note_id AND il.id=credit_note_lines.invoice_line_id)`},
	// Invoice tax lines referencing an invoice line must belong to the same invoice.
	{"invoice_tax_lines", `invoice_line_id IS NOT NULL AND NOT EXISTS (
  SELECT 1 FROM billing.invoice_lines il
  WHERE il.merchant_id=$1 AND il.id=invoice_tax_lines.invoice_line_id AND il.invoice_id=invoice_tax_lines.invoice_id)`},
}

func validateReferences(ctx context.Context, tx pgx.Tx, id billing.MerchantID, now time.Time) error {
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
	// Stored hosted-vault cards require a custody export. A card leaves the vault
	// only once erased_at is stamped (removal confirmed or provider reported gone).
	// Erased cards retain their billing history.
	if err := refuseRowsAs(ctx, tx, id, "platform_cards", "payment_methods", fmt.Sprintf(`custodian IN (%s) AND erased_at IS NULL`, sqlKindList(custodians.HostedKinds()))); err != nil {
		return err
	}
	if err := refuseRowsAs(ctx, tx, id, "platform_cards", "retired_credentials", fmt.Sprintf(`custodian IN (%s) AND erased_at IS NULL`, sqlKindList(custodians.HostedKinds()))); err != nil {
		return err
	}
	if err := refuseRows(ctx, tx, id, "payment_methods", `erasure_operation_id IS NOT NULL AND NOT EXISTS (
 SELECT 1 FROM billing.actions a WHERE a.merchant_id=$1 AND a.id=payment_methods.erasure_operation_id AND a.intent_type='method_delete')`); err != nil {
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
	// Restore preserves historical denormalized tiers, but a live subscription
	// must still agree with its product, as required by the ordinary tier
	// derivation and product-update guards. Include remaining paid access.
	if err := refuseRows(ctx, tx, id, "subscriptions", `deleted_at IS NULL
	 AND (status IN ('active','past_due') OR COALESCE(current_period_ends_at,ended_at)>$2::timestamptz)
	 AND EXISTS(SELECT 1 FROM billing.products p WHERE p.merchant_id=$1 AND p.id=subscriptions.product_id AND p.tier_group IS DISTINCT FROM subscriptions.tier_group)`, now); err != nil {
		return err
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
				return &Error{Code: "unsupported_state", Table: "payments", Err: fmt.Errorf("invoice collection %s does not name its canonical payment", row.BillingAction.ID)}
			}
		}
		next := rows[len(rows)-1].BillingAction.ID
		after = &next
	}
}

// invoiceCollectionCanonical reports whether a terminal invoice collection and
// the payment its payload names agree: a settled one wrote exactly its
// receipt's payment, any other wrote none.
func invoiceCollectionCanonical(row gen.ListInvoiceCollectionsForArchiveRow) bool {
	operation := row.BillingAction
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
		row.PaymentStatus == nil
}

// destructiveArchiveBarrier refuses moving a merchant's book while a
// destructive action may still take effect or an incident it would escape is
// open; deployment admission and hold history never travel with it.
func destructiveArchiveBarrier(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	table, err := gen.New(tx).DestructiveArchiveBarrier(ctx, id.UUID())
	if err != nil {
		return err
	}
	if table != "" {
		return &Error{Code: "unsupported_state", Table: table, Count: 1}
	}
	return nil
}

// validateHistoryPlans holds a restored configuration history's plan links to
// the PSPs they name. The screen read a link's Solana plan id by the link's own
// rail, as a history row has none: a link that says solana names a Solana PSP
// of the merchant, as a binding's foreign key does.
func validateHistoryPlans(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	return refuseRowsAs(ctx, tx, id, "invalid_artifact", "merchant_config_changes", `EXISTS (
 SELECT 1 FROM jsonb_each(CASE jsonb_typeof(changes->'fields'->'plans') WHEN 'object' THEN changes->'fields'->'plans' ELSE '{}'::jsonb END) side(name, links),
  jsonb_each(CASE jsonb_typeof(side.links) WHEN 'object' THEN side.links ELSE '{}'::jsonb END) link(key, value)
 WHERE link.value->>'rail' = 'solana' AND NOT EXISTS (
  SELECT 1 FROM billing.psps p WHERE p.merchant_id=$1 AND p.id::text = link.value->>'psp_id' AND p.rail = 'solana'))`)
}
