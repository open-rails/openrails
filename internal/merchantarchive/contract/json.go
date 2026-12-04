package contract

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var initialMembershipTermsJSON = object(map[string]jsonRule{"collection_policy": textValue, "subscription_id": uuidValue, "payment_id": uuidValue, "customer_id": uuidValue, "psp_id": uuidValue, "product_id": uuidValue, "price_id": uuidValue, "payment_method_id": uuidValue, "product_name": textValue, "quantity": integerValue, "amount": moneyStringValue, "recurring_amount": moneyStringValue, "currency": textValue, "accepted_at": textValue, "period_start": textValue, "period_end": textValue, "pending": booleanValue, "cancel_after_initial": booleanValue, "access_duration_hours": nullable(integerValue), "provider_access_default": booleanValue,
	"recurring_interval_months": integerValue, "calendar_anchor": textValue, "calendar_access_default": booleanValue,
	"replaces": object(map[string]jsonRule{"subscription_id": uuidValue, "price_id": uuidValue, "period_end": textValue, "credit": moneyStringValue}),
	"adds":     object(map[string]jsonRule{"from_quantity": integerValue})})

var creditGrantJSON = nullable(func(v any) bool {
	if !object(map[string]jsonRule{"amount": moneyStringValue, "currency": textValue, "expires_after_days": integerValue, "starts_at": textValue, "expires_at": nullable(textValue)})(v) {
		return false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return false
	}
	var snapshot models.CreditGrantSnapshot
	return json.Unmarshal(raw, &snapshot) == nil && snapshot.Validate() == nil
})

var acceptedRenewalJSON = object(map[string]jsonRule{
	"credit_grant": creditGrantJSON,
	"psp_id":       uuidValue, "subscription_id": uuidValue, "customer_id": uuidValue,
	"from_price_id": uuidValue, "from_product_id": uuidValue, "price_id": uuidValue, "product_id": uuidValue,
	"product_name": textValue, "quantity": integerValue, "amount": moneyStringValue, "currency": textValue,
	"period_start": textValue, "period_end": textValue, "access_duration_hours": nullable(integerValue), "provider_access_default": booleanValue,
	"scheduled_change_at": textValue, "price_migration_id": uuidValue, "recurring_interval_months": integerValue, "calendar_anchor": textValue, "calendar_access_default": booleanValue,
})

var refundPayloadJSON = object(map[string]jsonRule{"original_payment_id": uuidValue, "reservation_id": uuidValue, "amount_cents": integerValue, "currency": textValue,
	"reason": textValue, "refund_reason": refundReasonValue, "revoke_access": booleanValue, "provider_target": textValue, "provider_transaction_id": textValue})
var refundEvidenceJSON = nullable(object(map[string]jsonRule{"provider_refund_id": textValue, "refund_status": textValue, "recovered_receipt": booleanValue, "verified_existing": booleanValue,
	"destructive_no_effect": booleanValue, "status_code": integerValue, "response_code": integerValue, "failure_reason": textValue, "operator_resolution": operatorResolutionJSON}))

// ccbillRefundEvidenceJSON is what a CCBill refund read and was answered; its
// refund id comes from CCBill's Refund notice, on the booked reservation.
var ccbillRefundEvidenceJSON = nullable(object(map[string]jsonRule{"rail_subscription_id": textValue, "amount": textValue, "results": textValue, "refund_refused": textValue,
	"raw_status": textValue, "timesRebilled": integerValue, "refundsIssued": integerValue, "voidsIssued": integerValue, "chargebacksIssued": integerValue,
	"via_verifier": booleanValue, "booked": booleanValue, "refund_sent_at": textValue, "refund_confirmed_at": textValue, "provider_reference": textValue,
	"destructive_no_effect": booleanValue, "destructive_before_effect": booleanValue, "operator_resolution": operatorResolutionJSON}))

func refundReasonValue(v any) bool { s, ok := v.(string); return ok && billing.RefundReason(s).Valid() }

// mandateJSON is the mandate lineage an operation cites; it is not card data.
var mandateJSON = object(map[string]jsonRule{"id": uuidValue, "kind": textValue, "initial_transaction_id": textValue, "network_transaction_id": textValue, "transaction_link_id": textValue})
var frozenInstrumentJSON = object(map[string]jsonRule{"psp_id": uuidValue, "custodian": textValue, "custodian_id": uuidValue, "rail_customer_ref": textValue, "rail_method_ref": textValue, "mandate": mandateJSON})

type jsonRule func(any) bool

// solanaPlanID is a Solana plan id: the Subscriptions program's u64 in
// decimal. It is an identifier, not text: one in about 27 passes the card
// scan.
func solanaPlanID(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}
func solanaPlanIDValue(v any) bool { s, ok := v.(string); return ok && solanaPlanID(s) }

// historyFields is a history entry's changed fields: each "changed" (a
// credential) or its sides.
func historyFields(v any) bool {
	fields, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for name, x := range fields {
		side := historyValue
		if name == "plans" {
			side = historyPlans
		}
		if !safeText(name) || x != "changed" && !object(map[string]jsonRule{"before": side, "after": side})(x) {
			return false
		}
	}
	return true
}

// historyPlans is a price's plans, by PSP: a history value whose Solana
// links' plan_id is a plan id.
func historyPlans(v any) bool {
	links, ok := v.(map[string]any)
	if !ok {
		return historyValue(v)
	}
	rest := make(map[string]any, len(links))
	for psp, x := range links {
		if link, ok := x.(map[string]any); ok && link["rail"] == "solana" && solanaPlanIDValue(link["plan_id"]) {
			link = maps.Clone(link)
			delete(link, "plan_id")
			x = link
		}
		rest[psp] = x
	}
	return historyValue(rest)
}

// historyValue is any JSON whose every string is safe text.
func historyValue(v any) bool {
	switch x := v.(type) {
	case nil, bool:
		return true
	case string:
		return safeText(x)
	case json.Number:
		return numberValue(x)
	case []any:
		for _, item := range x {
			if !historyValue(item) {
				return false
			}
		}
		return true
	case map[string]any:
		for k, item := range x {
			if !safeText(k) || !historyValue(item) {
				return false
			}
		}
		return true
	}
	return false
}

// Application metadata is opaque JSON. The bounded parser validates its syntax;
// the archive preserves it without interpreting keys or filtering string values.
func metadataJSON(any) bool { return true }

func textValue(v any) bool  { s, ok := v.(string); return ok && safeText(s) }
func phoneValue(v any) bool { s, ok := v.(string); return ok && safePhone(s) }
func uuidValue(v any) bool  { s, ok := v.(string); return ok && uuidPattern.MatchString(s) }
func sha256Value(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func clientNetworkDigest(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) != base64.RawURLEncoding.EncodedLen(16) || !safeText(s) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(decoded) == 16
}

func integerValue(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	_, err := strconv.ParseInt(n.String(), 10, 64)
	return err == nil
}
func unsignedValue(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(n.String(), 10, 64)
	return err == nil
}
func moneyStringValue(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && strconv.FormatInt(n, 10) == s
}

// hoursText is a positive whole number of hours in canonical decimal.
func hoursText(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && strconv.Itoa(n) == s && n > 0 && n <= syntax.MaxDurationHours
}
func booleanValue(v any) bool { _, ok := v.(bool); return ok }
func numberValue(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	f, err := n.Float64()
	return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}
func nullable(r jsonRule) jsonRule { return func(v any) bool { return v == nil || r(v) } }
func object(fields map[string]jsonRule) jsonRule {
	return func(v any) bool {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		for k, x := range m {
			r, ok := fields[k]
			if !ok || !r(x) {
				return false
			}
		}
		return true
	}
}
func dictionary(r jsonRule) jsonRule {
	return func(v any) bool {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		for k, x := range m {
			if !safeText(k) || !r(x) {
				return false
			}
		}
		return true
	}
}

func lowBalanceAmountsJSON(v any) bool {
	amounts, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for currency, value := range amounts {
		if moneyutil.NormalizeCurrency(currency) != currency || moneyutil.ValidateCurrency(currency) != nil {
			return false
		}
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		if amount, err := number.Int64(); err != nil || amount < 0 {
			return false
		}
	}
	return true
}

func array(r jsonRule) jsonRule {
	return func(v any) bool {
		a, ok := v.([]any)
		if !ok {
			return false
		}
		for _, x := range a {
			if !r(x) {
				return false
			}
		}
		return true
	}
}

var emptyObject = object(map[string]jsonRule{})

// Provider adapters retain these public routing fields after price binding
// identities move into dedicated columns. Preserve their string values; an
// unrecognized field must be reviewed instead of silently lost in an archive.
var priceBindingConfigurationJSON = object(map[string]jsonRule{
	"product_id": textValue, "provider": textValue, "lookup_key": textValue, "enabled": textValue,
	"provider_billing_interval_hours":  textValue,
	"provider_billing_interval_months": textValue,
	"token":                            textValue, "mint": textValue, "mint_symbol": textValue,
	"amount_base_units": textValue, "period_hours": textValue,
	"created_at": textValue, "merchant_address": textValue, "treasury": textValue,
})

var providerPriceSnapshotJSON = nullable(object(map[string]jsonRule{
	"psp_key": textValue, "psp_id": uuidValue, "rail": textValue,
	"plan_id": textValue, "price_id": textValue, "flex_id": textValue, "recurring_billing_option_id": textValue,
	"product_id": textValue, "provider": textValue, "lookup_key": textValue,
	"provider_billing_interval_hours": textValue, "provider_billing_interval_months": textValue,
}))

var budgetWindow = object(map[string]jsonRule{"key": textValue, "window_seconds": integerValue, "limit": integerValue, "currency": textValue})
var contactsJSON = array(object(map[string]jsonRule{"name": textValue, "email": textValue}))
var operatorResolutionJSON = object(map[string]jsonRule{"actor": textValue, "reason": textValue, "resolved_at": textValue, "step": textValue, "not_executed": booleanValue, "provider_reference": textValue})
var rateJSON = object(map[string]jsonRule{
	"model": textValue,
	"per_unit": object(map[string]jsonRule{
		"unit_amount": moneyStringValue, "divide_by": integerValue, "round": textValue, "maximum_amount": moneyStringValue,
		"matrix": object(map[string]jsonRule{"dimension": textValue, "cells": dictionary(object(map[string]jsonRule{"unit_amount": moneyStringValue, "maximum_amount": moneyStringValue}))}),
	}),
	"tiered":  object(map[string]jsonRule{"mode": textValue, "tiers": array(object(map[string]jsonRule{"up_to": nullable(integerValue), "unit_amount": moneyStringValue, "flat_amount": moneyStringValue}))}),
	"package": object(map[string]jsonRule{"amount": moneyStringValue, "package_size": integerValue, "free_units": integerValue}),
})

// pinnedRateCardJSON is a rate card as an admission pins it.
var pinnedRateCardJSON = object(map[string]jsonRule{"price_id": textValue, "currency": textValue, "meter_key": textValue, "event_type": textValue, "value_property": textValue, "aggregation": textValue,
	"group_by": dictionary(textValue), "filter": dictionary(array(textValue)), "included": integerValue, "price": rateJSON})

var collectedReceiptJSON = object(map[string]jsonRule{
	"stripe_engine": object(map[string]jsonRule{"one_time": booleanValue, "customer_initiated": booleanValue, "refunded_amount_minor": moneyStringValue, "refunded": booleanValue, "disputed": booleanValue, "payment_intent_id": textValue, "charge_id": textValue, "customer_ref": textValue, "method_ref": textValue, "amount_minor": moneyStringValue, "currency": textValue, "merchant_id": uuidValue, "psp_id": uuidValue, "customer_id": uuidValue, "operation_id": uuidValue, "initial": booleanValue, "renewal_terms_sha256": sha256Value}),
	"version":       integerValue, "family": textValue,
	"binding": object(map[string]jsonRule{"operation_id": uuidValue, "merchant_id": uuidValue, "psp_id": uuidValue, "kind": textValue, "payload_sha256": sha256Value}),
	"nmi":     object(map[string]jsonRule{"transaction_id": textValue, "order_reference": textValue, "customer_vault_id": textValue, "vault_billing_id": textValue, "amount": moneyStringValue, "currency": textValue, "approved": booleanValue, "card_brand": textValue, "card_last4": textValue}),
	"stripe":  object(map[string]jsonRule{"invoice_id": textValue, "status": textValue, "customer_id": textValue, "payment_method_id": textValue, "amount_paid": moneyStringValue, "currency": textValue, "charge_id": textValue, "payment_intent_id": textValue, "collection_key": textValue, "charged_amount": moneyStringValue, "charge_currency": textValue, "charge_customer_id": textValue, "charge_paid": booleanValue, "charge_captured": booleanValue, "charge_status": textValue, "charge_invoice_id": textValue, "charge_payment_intent_id": textValue}),
})

var receiptBindingJSON = object(map[string]jsonRule{"operation_id": uuidValue, "merchant_id": uuidValue, "psp_id": uuidValue, "kind": textValue, "payload_sha256": sha256Value})

// Provider-operation envelopes retain their exact structured shapes.
// An unsupported shape is a refusal, never a lossy rewrite of a replay body.
var instrumentJSON = object(map[string]jsonRule{
	"psp_id": uuidValue, "custodian": textValue, "custodian_id": uuidValue,
	"rail_customer_ref": textValue, "rail_method_ref": textValue,
	"mandate": mandateJSON,
})

// Temporary encrypted capture secrets are deliberately absent. Only terminal
// nonsecret binding/history has a portable shape; semantic validation below
// uses the same decoder as the purchase service.
var captureJSON = object(map[string]jsonRule{
	"request_fingerprint": sha256Value, "merchant_id": uuidValue, "customer_id": uuidValue, "psp_id": uuidValue, "custodian_id": uuidValue,
	"account_id": textValue, "environment": textValue, "profile_id": textValue, "public_api_key": textValue, "api_base_url": textValue, "sdk_url": textValue,
	"vendor_customer_id": textValue, "vendor_session_id": textValue, "expires_at": textValue, "payment_method_id": uuidValue, "vendor_method_id": textValue, "accepted_token_hash": sha256Value,
})

var jsonRules = map[string]jsonRule{
	"products.credit_grant":                             nullable(object(map[string]jsonRule{"currency": textValue, "amount": nullable(moneyStringValue), "from_payment": booleanValue, "expires_after_days": integerValue})),
	"prices.provider_snapshot":                          providerPriceSnapshotJSON,
	"prices.customer_amount":                            nullable(object(map[string]jsonRule{"min_amount": moneyStringValue, "max_amount": moneyStringValue})),
	"prices.metered_terms":                              nullable(object(map[string]jsonRule{"filter": dictionary(array(textValue)), "included": integerValue, "pricing": rateJSON})),
	"prices.quantity":                                   nullable(object(map[string]jsonRule{"min": integerValue, "max": integerValue})),
	"provider_intents.nmi_vault_delete.payload":         object(map[string]jsonRule{"billing_entry_only": booleanValue, "user_id": uuidValue, "payment_method_id": uuidValue, "rail_customer_ref": textValue, "rail_method_ref": textValue}),
	"provider_intents.nmi_vault_delete.result_evidence": object(map[string]jsonRule{"deleted": booleanValue, "verified_absent": booleanValue, "verified_entry_absent": booleanValue, "already_absent": booleanValue, "no_rail_customer_ref": booleanValue, "vault_id": textValue, "billing_id": textValue, "scoped_to_billing_entry": textValue}),

	"provider_intents.nmi_vault_discard.payload":         object(map[string]jsonRule{"vault_id": textValue}),
	"provider_intents.nmi_vault_discard.result_evidence": object(map[string]jsonRule{"deleted": booleanValue, "already_absent": booleanValue, "verified_absent": booleanValue, "vault_id": textValue}),
	"provider_intents.platform_method_delete.payload": object(map[string]jsonRule{
		"customer_id": uuidValue, "payment_method_id": uuidValue, "instrument": instrumentJSON, "tenant_id": textValue, "environment": textValue,
	}),
	"provider_intents.platform_method_delete.result_evidence": object(map[string]jsonRule{"verified_absent": booleanValue, "vendor_method_id": textValue}),
	"provider_intents.hyperswitch_method_delete.payload": object(map[string]jsonRule{
		"customer_id": uuidValue, "payment_method_id": uuidValue, "instrument": instrumentJSON, "environment": textValue, "detach_only": booleanValue,
		"binding": object(map[string]jsonRule{"account_id": textValue, "profile_id": textValue, "api_base_url": textValue}),
	}),
	"provider_intents.hyperswitch_method_delete.result_evidence": object(map[string]jsonRule{"physically_deleted": booleanValue, "detached": booleanValue, "vendor_method_id": textValue}),

	// The completed collection operation retains its frozen instrument and
	// accepted terms for replay; none of these fields contains card data.
	"provider_intents.invoice_collection.payload": object(map[string]jsonRule{
		"order_captcha_subjects": array(textValue),
		"initiator":              textValue,
		"order_id":               uuidValue, "invoice_id": uuidValue, "customer_id": uuidValue, "payment_id": uuidValue, "payment_method_id": uuidValue,
		"rail": textValue, "currency": textValue, "amount": integerValue, "amount_minor": integerValue, "description": textValue, "provider_customer_ref": textValue,
		"hyperswitch": object(map[string]jsonRule{"account_id": textValue, "profile_id": textValue, "api_base_url": textValue}),
		"instrument":  object(map[string]jsonRule{"psp_id": uuidValue, "custodian": textValue, "custodian_id": uuidValue, "rail_customer_ref": textValue, "rail_method_ref": textValue, "mandate": mandateJSON}),
	}),
	"provider_intents.invoice_collection.result_evidence": nullable(object(map[string]jsonRule{
		"qualified_receipt": collectedReceiptJSON,

		"transaction_id": textValue, "external_invoice_id": textValue, "rail": textValue,
		"declined": booleanValue, "failure_code": textValue, "failure_message": textValue, "not_executed": booleanValue,
		"advice_code": textValue, "network_advice_code": textValue, "network_decline_code": textValue,
		"not_executed_code": textValue, "submitted_at": textValue, "provider_contradiction": textValue, "verified_existing": booleanValue,
		"operator_resolution":               operatorResolutionJSON,
		"qualified_collection_nonexecution": object(map[string]jsonRule{"binding": receiptBindingJSON, "submitted_at": textValue, "code": textValue, "reason": textValue}),
	})),
	"provider_intents.subscription_collection.payload": object(map[string]jsonRule{
		"order_captcha_subjects": array(textValue),
		"initiator":              textValue, "requested_payment_method_id": uuidValue,
		"renewal": acceptedRenewalJSON, "previous_period_end": textValue, "accepted_at": textValue,
		"payment_method_id": uuidValue, "instrument": frozenInstrumentJSON,
		"hyperswitch": object(map[string]jsonRule{"account_id": textValue, "profile_id": textValue, "api_base_url": textValue}),
		"attempt":     integerValue, "failure_count": integerValue, "amount_minor": moneyStringValue, "order_reference": uuidValue, "order_id": uuidValue,
	}),
	"provider_intents.subscription_collection.result_evidence": nullable(object(map[string]jsonRule{
		"cancel_revoked_access_at": textValue,
		"stripe_recurring_decline": object(map[string]jsonRule{"decline_code": textValue, "advice_code": textValue, "network_advice_code": textValue, "network_decline_code": textValue, "binding": receiptBindingJSON, "failure_code": textValue, "payment_intent_id": textValue}),
		"failure_code":             textValue, "stripe_payment_intent_id": textValue, "authentication_required": booleanValue,
		"qualified_receipt": collectedReceiptJSON, "transaction_id": textValue, "rail": textValue, "verified_existing": booleanValue,
		"submitted_at": textValue, "declined": booleanValue, "response_code": integerValue, "not_executed": booleanValue, "not_executed_code": textValue,
		"operator_resolution":               operatorResolutionJSON,
		"collection_candidate":              object(map[string]jsonRule{"binding": receiptBindingJSON, "transaction_id": textValue, "external_invoice_id": textValue}),
		"rebill_decline":                    object(map[string]jsonRule{"declined_at": textValue, "binding": receiptBindingJSON, "response_code": integerValue, "provider_reference": textValue, "issuer_code": textValue, "issuer_text": textValue, "card_bin": textValue, "response_text": textValue}),
		"qualified_collection_nonexecution": object(map[string]jsonRule{"binding": receiptBindingJSON, "submitted_at": textValue, "code": textValue, "reason": textValue}),
	})),
	"provider_intents.nmi_recurring_confirmation.payload": object(map[string]jsonRule{
		"subscription_id": uuidValue, "customer_id": uuidValue, "payment_method_id": uuidValue,
		"follows_default": booleanValue,
		"card_version":    integerValue, "mandate_id": uuidValue, "instrument": frozenInstrumentJSON,
		"rail": textValue, "schedule": textValue, "period_end": textValue,
		"order_reference": textValue, "accepted_at": textValue,
	}),
	"provider_intents.nmi_recurring_confirmation.result_evidence": object(map[string]jsonRule{
		"confirmation_submitted_at": textValue,
		"confirmation_answer":       object(map[string]jsonRule{"transaction_id": textValue, "response_code": integerValue}),
		"transaction_id":            textValue, "response_code": integerValue, "not_executed": booleanValue,
	}),
	"provider_intents.manual_rebill.payload": object(map[string]jsonRule{
		"order_captcha_subjects": array(textValue),
		"initiator":              textValue, "requested_payment_method_id": uuidValue,
		"renewal":           acceptedRenewalJSON,
		"payment_method_id": uuidValue, "rail": textValue, "rail_subscription_id": textValue, "order_reference": uuidValue,
		"attempt": integerValue, "failure_count": integerValue, "amount_minor": moneyStringValue,
		"instrument": frozenInstrumentJSON,
	}),
	"provider_intents.manual_rebill.result_evidence": nullable(object(map[string]jsonRule{
		"qualified_receipt": collectedReceiptJSON, "transaction_id": textValue, "rail": textValue, "verified_existing": booleanValue,
		"declined": booleanValue, "response_code": integerValue, "not_executed": booleanValue, "submitted_at": textValue,
		"operator_resolution": operatorResolutionJSON,
		"rebill_preparation": object(map[string]jsonRule{
			"binding": receiptBindingJSON, "subscription_id": textValue, "customer_vault_id": textValue, "amount": textValue, "next_billing_date": textValue,
			"plan": object(map[string]jsonRule{"object": textValue, "id": textValue, "plan_name": textValue, "plan_amount": textValue, "plan_payments": textValue, "day_frequency": textValue, "month_frequency": textValue, "day_of_month": textValue}),
		}),
		"rebill_decline": object(map[string]jsonRule{"declined_at": textValue, "binding": receiptBindingJSON, "response_code": integerValue, "provider_reference": textValue, "issuer_code": textValue, "issuer_text": textValue, "card_bin": textValue, "response_text": textValue}),
	})),
	"payments.metadata":       metadataJSON,
	"payment_methods.capture": nullable(captureJSON),
	"payment_methods.billing_details": nullable(object(map[string]jsonRule{"name": textValue, "email": textValue, "phone": textValue,
		"address": object(map[string]jsonRule{"line1": textValue, "line2": textValue, "city": textValue, "state": textValue, "postal_code": textValue, "country": textValue})})),
	// Retained sale payloads include the terms the qualified receipt binds.
	"provider_intents.nmi_sale.payload": object(map[string]jsonRule{
		"order_captcha_subjects": array(textValue),
		"request_fingerprint":    sha256Value, "provider": textValue, "psp": textValue, "amount": moneyStringValue, "currency": textValue, "description": textValue, "user_id": uuidValue, "e2e_run_id": textValue,
		"payment_method_id": uuidValue, "payment_id": uuidValue, "accepted_at": textValue,
		"instrument":     frozenInstrumentJSON,
		"client_network": clientNetworkDigest,
		// A sale retains its payable and the card it saved.
		"order_id": uuidValue, "checkout_session_id": uuidValue, "recurring": booleanValue, "new_card": booleanValue, "token": textValue, "fingerprint": textValue, "reuse": booleanValue, "purchase_scoped": booleanValue,
		"hyperswitch": object(map[string]jsonRule{"account_id": textValue, "profile_id": textValue, "api_base_url": textValue}),
		"billing":     object(map[string]jsonRule{"first_name": textValue, "last_name": textValue, "address1": textValue, "address2": textValue, "city": textValue, "state": textValue, "zip": textValue, "country": textValue, "phone": phoneValue, "email": textValue}),
		"card":        object(map[string]jsonRule{"brand": textValue, "last4": textValue, "exp_month": integerValue, "exp_year": integerValue}),
	}),
	"provider_intents.nmi_sale.result_evidence": nullable(object(map[string]jsonRule{
		"stripe_payment_intent_id": textValue, "authentication_required": booleanValue, "decline_code": textValue,
		"qualified_receipt": collectedReceiptJSON, "sale_submitted": booleanValue, "submitted_at": textValue, "transaction_id": textValue, "payment_id": uuidValue, "delayed_start": textValue,
		"declined": booleanValue, "not_executed": booleanValue, "request_refused": booleanValue, "response_code": integerValue, "localization_id": textValue, "operator_resolution": operatorResolutionJSON,
		"duplicate_refused": booleanValue, "gateway_refused": booleanValue, "failure_code": textValue, "resolved_absent": booleanValue,
		"released_unconfirmed": booleanValue, "release_reason": textValue,
		"avs_response": textValue, "cvv_response": textValue, "decline_transaction_id": textValue, "card_brand": textValue, "card_last4": textValue,
	})),
	"provider_intents.initial_membership.payload": object(map[string]jsonRule{
		"terms":               initialMembershipTermsJSON,
		"instrument":          object(map[string]jsonRule{"psp_id": uuidValue, "custodian": textValue, "custodian_id": uuidValue, "rail_customer_ref": textValue, "rail_method_ref": textValue, "mandate": mandateJSON}),
		"native_schedule":     object(map[string]jsonRule{"plan_id": textValue, "start_date": textValue, "day_frequency": integerValue, "plan_payments": integerValue, "card": object(map[string]jsonRule{"FirstName": textValue, "LastName": textValue, "Address1": textValue, "City": textValue, "State": textValue, "Zip": textValue, "Country": textValue})}),
		"hyperswitch":         object(map[string]jsonRule{"account_id": textValue, "profile_id": textValue, "api_base_url": textValue}),
		"request_fingerprint": sha256Value, "purchase_idempotency_key": textValue, "psp": textValue, "email": textValue, "e2e_run_id": textValue, "requested_price": textValue,
	}),
	"provider_intents.initial_membership.result_evidence": nullable(object(map[string]jsonRule{
		"stripe_payment_intent_id": textValue, "authentication_required": booleanValue,
		"qualified_initial_refusal": object(map[string]jsonRule{"binding": receiptBindingJSON, "kind": textValue, "response_code": integerValue, "localization_id": textValue, "stripe_payment_intent_id": textValue, "stripe_failure_code": textValue, "stripe_decline_code": textValue, "advice_code": textValue, "network_advice_code": textValue, "network_decline_code": textValue}),
		"qualified_receipt":         collectedReceiptJSON, "initial_submitted": booleanValue, "not_executed": booleanValue, "request_refused": booleanValue, "operator_resolution": operatorResolutionJSON,
		"qualified_enrollment": object(map[string]jsonRule{"binding": receiptBindingJSON, "facts": object(map[string]jsonRule{
			"vault_billing_id": textValue, "order_reference": textValue, "po_number": textValue, "next_charge_date": textValue,
			"subscription": object(map[string]jsonRule{"object": textValue, "id": textValue, "start_date": textValue, "next_billing_date": textValue, "amount": textValue, "customer_vault_id": textValue, "delayed_condition": textValue, "paused_subscription": nullable(func(v any) bool { return textValue(v) || booleanValue(v) || integerValue(v) }), "plan": object(map[string]jsonRule{"object": textValue, "id": textValue, "plan_name": textValue, "plan_amount": textValue, "plan_payments": textValue, "day_frequency": textValue, "month_frequency": textValue, "day_of_month": textValue})}),
		})}),
		"candidate_subscription_ids": array(textValue), "transaction_id": textValue, "subscription_id": uuidValue, "status": textValue, "message": textValue, "delayed_start": textValue, "verified_existing": booleanValue,
		"declined": booleanValue, "response_code": integerValue, "localization_id": textValue, "provider_subscription_id": textValue,
	})),

	// A configuration history entry: its fields' values as the catalog and
	// configuration documents hold them, credentials only as "changed".
	"merchant_config_changes.changes": object(map[string]jsonRule{"version": integerValue, "revision": integerValue, "application_id": textValue,
		"fields": historyFields,
		"move":   object(map[string]jsonRule{"price_id": textValue, "archived": booleanValue}),
		"keys":   array(textValue), "from": textValue, "to": textValue, "price_id": textValue, "archived": booleanValue}),
	"subscriptions.tier_change_receipt": nullable(object(map[string]jsonRule{"signature": textValue, "price_id": uuidValue, "subscription_id": uuidValue, "amount_due_now": integerValue,
		"currency": textValue, "next_charge_amount": integerValue, "next_charge_date": textValue, "is_upgrade": booleanValue})),
	"subscriptions.rail_state": nullable(object(map[string]jsonRule{"subscriber_wallet": solanaAddress, "plan_created_at": unsignedText})),

	"checkout_sessions.last_payment_error": object(map[string]jsonRule{"reason": textValue, "message": textValue, "field": textValue}),
	"checkout_session_lines.credit_grant":  nullable(object(map[string]jsonRule{"amount": moneyStringValue, "currency": textValue, "expires_after_days": integerValue})),
	"invoices.last_payment_error":          object(map[string]jsonRule{"reason": textValue, "message": textValue, "field": textValue}),
	"catalog_meters.group_by":              nullable(dictionary(textValue)),
	"price_psp_bindings.configuration":     priceBindingConfigurationJSON,
	"invoices.tax":                         nullable(emptyObject), "invoices.billing_contacts": nullable(contactsJSON),
	// An invoice line's credit benefit per unit, frozen when the invoice was made.
	"invoice_lines.credit_grant": nullable(object(map[string]jsonRule{"amount": moneyStringValue, "currency": textValue, "expires_after_days": integerValue})),
	"customers.invoice_tax":      nullable(emptyObject), "customers.invoice_billing_contacts": nullable(contactsJSON),
	"customers.low_balance_amounts":  lowBalanceAmountsJSON,
	"event_store.usage_events.event": metadataJSON,
	// A page or wallet collection's state: its hosted page (Stripe Checkout,
	// or a CCBill FlexForm with what it sold), Solana quote or subscribe.
	"provider_intents.rail_state": nullable(object(map[string]jsonRule{
		"flow": textValue, "return_url": textValue, "checkout_session_id": textValue, "checkout_url": checkoutURL,
		"flex_id": textValue, "recurring_billing_option_id": textValue, "username": textValue, "interval_hours": hoursText, "price_id": uuidValue,
		"token_symbol": textValue, "token_mint": textValue, "token_decimals": textValue, "recipient": textValue, "token_amount": moneyStringValue,
		"token_price_usd": numberValue, "fx_rate": numberValue, "fx_currency": textValue, "quoted_at": textValue, "quote_expires_at": textValue,
		"plan_id": solanaPlanIDValue, "mint_symbol": textValue, "amount_base_units": moneyStringValue, "period_hours": textValue, "plan_created_at": textValue,
		"payer": textValue, "subscriber_wallet": textValue, "subscription_pda": textValue, "plan_owner": textValue, "treasury": textValue,
		// A Solana Pay collection's watch of its reference.
		"watch_ends_at": instantValue, "seen_until": textValue, "scan_stack": array(textValue), "scan_below": textValue,
		"built_transaction": textValue, "built_valid_height": unsignedText,
	})),
	"provider_intents.solana_pull.payload":         solanaPullPayloadJSON,
	"provider_intents.solana_pull.result_evidence": solanaPullEvidenceJSON,
	"provider_intents.payload":                     nullable(emptyObject),
	// A refund's accepted terms and how it ended: settled, or released with
	// nothing refunded. A slimmed tombstone keeps no evidence.
	"provider_intents.nmi_refund.payload":            refundPayloadJSON,
	"provider_intents.stripe_refund.payload":         refundPayloadJSON,
	"provider_intents.ccbill_refund.payload":         refundPayloadJSON,
	"provider_intents.ccbill_refund.result_evidence": ccbillRefundEvidenceJSON,
	"provider_intents.nmi_refund.result_evidence":    refundEvidenceJSON,
	"provider_intents.stripe_refund.result_evidence": refundEvidenceJSON,
	"provider_intents.result_evidence":               nullable(object(map[string]jsonRule{"code": textValue, "transaction_id": textValue, "response_code": integerValue, "retokenize": booleanValue, "verified_absent": booleanValue, "object_id": textValue, "already_inactive": booleanValue, "archived": booleanValue, "verified_inactive": booleanValue, "plan_pda": textValue, "already_sunset": booleanValue, "sunset": booleanValue, "signature": textValue, "verified_sunset": booleanValue, "operator_resolution": operatorResolutionJSON, "push_sent_at": textValue})),
	// A Solana plan change's frozen agreement, and how its chain outcome ended.
	"provider_intents.solana_tier_change.payload": object(map[string]jsonRule{
		"reference": textValue, "last_valid_block_height": unsignedValue, "old_subscription_id": uuidValue, "customer_id": uuidValue, "old_period_ends_at": nullable(textValue),
		"price_id": uuidValue, "product_id": uuidValue, "new_subscription_pda": textValue, "plan_owner": textValue, "treasury": textValue,
		"plan_id": unsignedValue, "mint_symbol": textValue, "amount_base_units": unsignedValue, "period_hours": unsignedValue, "plan_created_at": integerValue,
		"amount": integerValue, "currency": textValue, "upgrade": booleanValue, "first_charge_base_units": unsignedValue, "first_charge_micros": integerValue, "prepared_at": textValue,
	}),
	"provider_intents.solana_tier_change.result_evidence": nullable(object(map[string]jsonRule{
		"transaction_id": textValue, "never_landed": textValue, "operator_resolution": operatorResolutionJSON,
	})),
}

// validateJSON checks raw against field's rule. Its errors name keys, never
// values.
func validateJSON(field, raw string) error {
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	v, err := readJSON(d, 0)
	if err != nil {
		return errors.New("invalid JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	r, ok := jsonRules[field]
	if !ok {
		return errors.New("no JSON contract")
	}
	if !r(v) {
		return refusedKeys(r, v)
	}
	return nil
}

// refusedKeys names the top-level keys a refused object fails on alone; a
// refusal no one key explains is the object's as a whole.
func refusedKeys(r jsonRule, v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return errors.New("unsupported JSON contract")
	}
	var keys []string
	for k, x := range m {
		if !r(map[string]any{k: x}) {
			name := "an unsafe key"
			if len(k) <= 64 && safeText(k) {
				name = strconv.Quote(k)
			}
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		return errors.New("unsupported JSON contract: its fields together")
	}
	slices.Sort(keys)
	return fmt.Errorf("unsupported JSON contract at %s", strings.Join(keys, ", "))
}

// checkoutURL is a hosted page's link. A CCBill FlexForm link's signature is
// the SHA-256 digest OpenRails signed it with, an identifier whose hex can
// hold a Luhn-valid digit run; the rest of the link is text.
func checkoutURL(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	link, err := url.Parse(s)
	if err != nil {
		return safeText(s)
	}
	query, err := url.ParseQuery(link.RawQuery)
	signature, signed := query["signature"]
	if err != nil || !signed {
		return safeText(s)
	}
	if len(signature) != 1 || !sha256Value(signature[0]) {
		return false
	}
	query.Del("signature")
	link.RawQuery = query.Encode()
	return safeText(link.String())
}

func readJSON(d *json.Decoder, depth int) (any, error) {
	if depth > 32 {
		return nil, fmt.Errorf("JSON too deep")
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := t.(json.Delim); ok {
		switch delim {
		case '{':
			m := map[string]any{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				key, ok := k.(string)
				if !ok {
					return nil, fmt.Errorf("invalid key")
				}
				if _, dup := m[key]; dup {
					return nil, fmt.Errorf("duplicate key")
				}
				v, err := readJSON(d, depth+1)
				if err != nil {
					return nil, err
				}
				m[key] = v
			}
			_, err = d.Token()
			return m, err
		case '[':
			a := []any{}
			for d.More() {
				v, err := readJSON(d, depth+1)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err = d.Token()
			return a, err
		default:
			return nil, fmt.Errorf("invalid delimiter")
		}
	}
	return t, nil
}

func safeText(s string) bool {
	if secretText(s) {
		return false
	}
	// One card detector for the whole product (internal/cardguard). The archive
	// used to carry its own Luhn scan, which read a UUID's dashes as card
	// formatting and therefore needed shape exemptions to stay usable — the
	// exemptions are what made it diverge. It can conservatively refuse a
	// numeric provider handle; it never exports one.
	return !cardguard.ContainsPAN(s)
}

// safePhone is safeText for a phone: an E.164 number after a + is no card.
func safePhone(s string) bool { return !secretText(s) && !cardguard.ContainsPhonePAN(s) }

func secretText(s string) bool {
	return strings.Contains(s, "-----BEGIN ") || strings.Contains(s, "sk_live_") || strings.Contains(s, "sk_test_")
}
