package merchantarchive

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

// shape is the keys a JSON object may hold, each with its value's shape; a
// nil shape is a value with no object in it.
type shape map[string]shape

func keys(names string) shape {
	s := shape{}
	for _, n := range strings.Fields(names) {
		s[n] = nil
	}
	return s
}

func (s shape) with(nested map[string]shape) shape {
	out := maps.Clone(s)
	maps.Copy(out, nested)
	return out
}

// check refuses a key the shape does not name, at any depth. Null is any
// value's.
func (s shape) check(v any) error {
	switch x := v.(type) {
	case map[string]any:
		if s == nil {
			return errors.New("an object where a value belongs")
		}
		for k, item := range x {
			name := "an unknown key"
			if len(k) <= 64 {
				name = strconv.Quote(k)
			}
			child, ok := s[k]
			if !ok {
				return fmt.Errorf("%s is no key of its writers", name)
			}
			if err := child.check(item); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	case []any:
		for _, item := range x {
			if err := s.check(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// operationShapes are what a provider operation retains, by intent type: the
// custody it froze (instrument, mandate, a HyperSwitch binding), a card's
// summary, the terms it accepted and the provider evidence it qualified. An
// unknown key is data no writer of ours put there, so it refuses the export
// and the restore. payload and result_evidence alone are every other type's.
var operationShapes = func() map[string]shape {
	mandate := keys("id kind initial_transaction_id network_transaction_id transaction_link_id")
	instrument := keys("psp_id custodian custodian_id rail_customer_ref rail_method_ref").with(map[string]shape{"mandate": mandate})
	hyperswitch := keys("account_id profile_id api_base_url")
	binding := keys("operation_id merchant_id psp_id kind payload_sha256")
	resolution := keys("actor reason resolved_at step not_executed provider_reference")
	nmiPlan := keys("object id plan_name plan_amount plan_payments day_frequency month_frequency day_of_month")
	receipt := keys("version family").with(map[string]shape{
		"binding": binding,
		"stripe_engine": keys("one_time customer_initiated refunded_amount_minor refunded disputed payment_intent_id charge_id customer_ref method_ref " +
			"amount_minor currency merchant_id psp_id customer_id operation_id initial renewal_terms_sha256"),
		"nmi": keys("transaction_id order_reference customer_vault_id vault_billing_id amount currency approved card_brand card_last4"),
		"stripe": keys("invoice_id status customer_id payment_method_id amount_paid currency charge_id payment_intent_id collection_key charged_amount " +
			"charge_currency charge_customer_id charge_paid charge_captured charge_status charge_invoice_id charge_payment_intent_id"),
	})
	nonexecution := keys("submitted_at code reason").with(map[string]shape{"binding": binding})
	rebillDecline := keys("declined_at response_code provider_reference issuer_code issuer_text card_bin response_text").with(map[string]shape{"binding": binding})
	renewal := keys("psp_id subscription_id customer_id from_price_id from_product_id price_id product_id product_name quantity amount currency period_start " +
		"period_end access_duration_hours provider_access_default scheduled_change_at price_migration_id recurring_interval_months calendar_anchor calendar_access_default").
		with(map[string]shape{"credit_grant": keys("amount currency expires_after_days starts_at expires_at")})
	refundPayload := keys("original_payment_id reservation_id amount_cents currency reason refund_reason revoke_access provider_target provider_transaction_id")
	refundEvidence := keys("provider_refund_id refund_status recovered_receipt verified_existing destructive_no_effect status_code response_code failure_reason").
		with(map[string]shape{"operator_resolution": resolution})
	return map[string]shape{
		"payload": {},
		"result_evidence": keys("code transaction_id response_code retokenize verified_absent object_id already_inactive archived verified_inactive plan_pda " +
			"already_sunset sunset signature verified_sunset push_sent_at").with(map[string]shape{"operator_resolution": resolution}),

		"nmi_vault_delete.payload":          keys("billing_entry_only user_id payment_method_id rail_customer_ref rail_method_ref"),
		"nmi_vault_delete.result_evidence":  keys("deleted verified_absent verified_entry_absent already_absent no_rail_customer_ref vault_id billing_id scoped_to_billing_entry"),
		"nmi_vault_discard.payload":         keys("vault_id"),
		"nmi_vault_discard.result_evidence": keys("deleted already_absent verified_absent vault_id"),
		"platform_method_delete.payload": keys("customer_id payment_method_id tenant_id environment").
			with(map[string]shape{"instrument": instrument}),
		"platform_method_delete.result_evidence": keys("verified_absent vendor_method_id"),
		"hyperswitch_method_delete.payload": keys("customer_id payment_method_id environment detach_only").
			with(map[string]shape{"instrument": instrument, "binding": hyperswitch}),
		"hyperswitch_method_delete.result_evidence": keys("physically_deleted detached vendor_method_id"),

		"invoice_collection.payload": keys("order_captcha_subjects initiator order_id invoice_id customer_id payment_id payment_method_id rail currency amount " +
			"amount_minor description provider_customer_ref").with(map[string]shape{"hyperswitch": hyperswitch, "instrument": instrument}),
		"invoice_collection.result_evidence": keys("transaction_id external_invoice_id rail declined failure_code failure_message not_executed advice_code " +
			"network_advice_code network_decline_code not_executed_code submitted_at provider_contradiction verified_existing").
			with(map[string]shape{"qualified_receipt": receipt, "operator_resolution": resolution, "qualified_collection_nonexecution": nonexecution}),
		"subscription_collection.payload": keys("order_captcha_subjects initiator requested_payment_method_id previous_period_end accepted_at payment_method_id " +
			"attempt failure_count amount_minor order_reference order_id").with(map[string]shape{"renewal": renewal, "instrument": instrument, "hyperswitch": hyperswitch}),
		"subscription_collection.result_evidence": keys("cancel_revoked_access_at failure_code stripe_payment_intent_id authentication_required transaction_id rail " +
			"verified_existing submitted_at declined response_code not_executed not_executed_code").with(map[string]shape{
			"stripe_recurring_decline": keys("decline_code advice_code network_advice_code network_decline_code failure_code payment_intent_id").
				with(map[string]shape{"binding": binding}),
			"qualified_receipt": receipt, "operator_resolution": resolution, "rebill_decline": rebillDecline, "qualified_collection_nonexecution": nonexecution,
			"collection_candidate": keys("transaction_id external_invoice_id").with(map[string]shape{"binding": binding}),
		}),
		"nmi_recurring_confirmation.payload": keys("subscription_id customer_id payment_method_id follows_default card_version mandate_id rail schedule " +
			"period_end order_reference accepted_at").with(map[string]shape{"instrument": instrument}),
		"nmi_recurring_confirmation.result_evidence": keys("confirmation_submitted_at transaction_id response_code not_executed").
			with(map[string]shape{"confirmation_answer": keys("transaction_id response_code")}),
		"manual_rebill.payload": keys("order_captcha_subjects initiator requested_payment_method_id payment_method_id rail rail_subscription_id order_reference " +
			"attempt failure_count amount_minor").with(map[string]shape{"renewal": renewal, "instrument": instrument}),
		"manual_rebill.result_evidence": keys("transaction_id rail verified_existing declined response_code not_executed submitted_at").with(map[string]shape{
			"qualified_receipt": receipt, "operator_resolution": resolution, "rebill_decline": rebillDecline,
			"rebill_preparation": keys("subscription_id customer_vault_id amount next_billing_date").with(map[string]shape{"binding": binding, "plan": nmiPlan}),
		}),
		"nmi_sale.payload": keys("order_captcha_subjects request_fingerprint provider psp amount currency description user_id e2e_run_id payment_method_id " +
			"payment_id accepted_at client_network order_id checkout_session_id recurring new_card token fingerprint reuse purchase_scoped").with(map[string]shape{
			"instrument": instrument, "hyperswitch": hyperswitch,
			"billing": keys("first_name last_name address1 address2 city state zip country phone email"),
			"card":    keys("brand last4 exp_month exp_year"),
		}),
		"nmi_sale.result_evidence": keys("stripe_payment_intent_id authentication_required decline_code sale_submitted submitted_at transaction_id payment_id " +
			"delayed_start declined not_executed request_refused response_code localization_id duplicate_refused gateway_refused failure_code resolved_absent " +
			"released_unconfirmed release_reason avs_response cvv_response decline_transaction_id card_brand card_last4").
			with(map[string]shape{"qualified_receipt": receipt, "operator_resolution": resolution}),
		"initial_membership.payload": keys("request_fingerprint purchase_idempotency_key psp email e2e_run_id requested_price").with(map[string]shape{
			"terms": keys("collection_policy subscription_id payment_id customer_id psp_id product_id price_id payment_method_id product_name quantity amount " +
				"recurring_amount currency accepted_at period_start period_end pending cancel_after_initial access_duration_hours provider_access_default " +
				"recurring_interval_months calendar_anchor calendar_access_default").
				with(map[string]shape{"replaces": keys("subscription_id price_id period_end credit"), "adds": keys("from_quantity")}),
			"instrument": instrument, "hyperswitch": hyperswitch,
			"native_schedule": keys("plan_id start_date day_frequency plan_payments").
				with(map[string]shape{"card": keys("FirstName LastName Address1 City State Zip Country")}),
		}),
		"initial_membership.result_evidence": keys("stripe_payment_intent_id authentication_required initial_submitted not_executed request_refused " +
			"candidate_subscription_ids transaction_id subscription_id status message delayed_start verified_existing declined response_code localization_id " +
			"provider_subscription_id").with(map[string]shape{
			"qualified_initial_refusal": keys("kind response_code localization_id stripe_payment_intent_id stripe_failure_code stripe_decline_code advice_code " +
				"network_advice_code network_decline_code").with(map[string]shape{"binding": binding}),
			"qualified_receipt": receipt, "operator_resolution": resolution,
			"qualified_enrollment": keys("").with(map[string]shape{"binding": binding, "facts": keys("vault_billing_id order_reference po_number next_charge_date").
				with(map[string]shape{"subscription": keys("object id start_date next_billing_date amount customer_vault_id delayed_condition paused_subscription").
					with(map[string]shape{"plan": nmiPlan})})}),
		}),
		"solana_pull.payload": keys("subscription_pda next_pull_at").with(map[string]shape{"agreement": keys("plan_fingerprint price_id product_id customer_id " +
			"description amount currency native_decimals token_amount token_decimals period_hours access_duration_hours provider_access_default quantity " +
			"retry_attempts episode_at previous_period_end").with(map[string]shape{"row": keys("merchant_id subscription_id psp_id subscriber_wallet authority_pda " +
			"subscription_pda plan_pda merchant_address treasury mint plan_created_at_fingerprint next_pull_at")})}),
		"solana_pull.result_evidence": keys("transaction_id verified_existing reverted_transaction_id expired_transaction_id not_executed needs_qualification " +
			"decline_code").with(map[string]shape{"execution": keys("intent_id claim_attempt signature submitted_at last_valid_block_height"),
			"solana_receipt": keys("signature period_start period_end mint treasury")}),
		"solana_tier_change.payload": keys("reference last_valid_block_height old_subscription_id customer_id old_period_ends_at price_id product_id " +
			"new_subscription_pda plan_owner treasury plan_id mint_symbol amount_base_units period_hours plan_created_at amount currency upgrade " +
			"first_charge_base_units first_charge_micros prepared_at"),
		"solana_tier_change.result_evidence": keys("transaction_id never_landed").with(map[string]shape{"operator_resolution": resolution}),
		"nmi_refund.payload":                 refundPayload,
		"stripe_refund.payload":              refundPayload,
		"ccbill_refund.payload":              refundPayload,
		"nmi_refund.result_evidence":         refundEvidence,
		"stripe_refund.result_evidence":      refundEvidence,
		"ccbill_refund.result_evidence": keys("rail_subscription_id amount results refund_refused raw_status timesRebilled refundsIssued voidsIssued " +
			"chargebacksIssued via_verifier booked refund_sent_at refund_confirmed_at provider_reference destructive_no_effect destructive_before_effect").
			with(map[string]shape{"operator_resolution": resolution}),
	}
}()
