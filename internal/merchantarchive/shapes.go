package merchantarchive

import (
	"maps"
	"strings"
)

// shape is what a JSON value may hold, by path: an object's keys, each with
// its value's shape ("*" any key), or a leaf's kind. A strict object refuses a
// key it does not name; an open one screens it as text. A leaf is text unless
// its kind exempts a value of that kind's own form (screen.go).
type shape struct {
	fields map[string]shape
	strict bool
	kind   leafKind
}

type leafKind int

const (
	screened leafKind = iota
	amount            // a canonical decimal integer: an amount, units, a count
	digest            // a SHA-256 in lowercase hex
	plan              // a Solana plan id, where the row's rail is solana
	link              // a hosted page's link and its one SHA-256 signature
	phone             // + and an E.164 number
	vault             // an NMI vault or billing id a server card entry derived
)

var leafKinds = map[string]leafKind{"amount": amount, "digest": digest, "plan": plan, "link": link, "phone": phone, "vault": vault}

// keys is a strict object of the named keys, each "name" or "name:kind".
func keys(names string) shape { return object(names, true) }

// open is an open object naming only its exempt leaves.
func open(names string) shape { return object(names, false) }

func object(names string, strict bool) shape {
	s := shape{fields: map[string]shape{}, strict: strict}
	for _, n := range strings.Fields(names) {
		name, kind, _ := strings.Cut(n, ":")
		k, ok := leafKinds[kind]
		if kind != "" && !ok {
			panic("merchantarchive: unknown leaf kind " + kind)
		}
		s.fields[name] = shape{strict: strict, kind: k}
	}
	return s
}

func (s shape) with(nested map[string]shape) shape {
	s.fields = maps.Clone(s.fields)
	maps.Copy(s.fields, nested)
	return s
}

// columnShapes are the exempt paths of JSON columns that are not provider
// operations' (operationShapes); payment_methods.capture is closed as its
// decoder reads it. Any other JSON column is all text.
var columnShapes = func() map[string]shape {
	rate := open("").with(map[string]shape{
		"per_unit": open("unit_amount:amount maximum_amount:amount divide_by:amount").with(map[string]shape{
			"matrix": open("").with(map[string]shape{"cells": open("").with(map[string]shape{"*": open("unit_amount:amount maximum_amount:amount")})}),
		}),
		"tiered":  open("").with(map[string]shape{"tiers": open("up_to:amount unit_amount:amount flat_amount:amount")}),
		"package": open("amount:amount package_size:amount free_units:amount"),
	})
	plans := open("").with(map[string]shape{"*": open("plan_id:plan")})
	usageSnapshot := open("stated:amount").with(map[string]shape{
		"charges": open("quantity:amount stated:amount"),
		"limits":  open("units:amount"),
	})
	return map[string]shape{
		"payment_methods.capture": keys("merchant_id customer_id psp_id custodian_id account_id environment profile_id public_api_key api_base_url sdk_url " +
			"vendor_customer_id vendor_session_id expires_at payment_method_id vendor_method_id request_fingerprint:digest accepted_token_hash:digest"),
		"payment_methods.billing_details":         open("phone:phone"),
		"customer_addresses.address":              keys("line1 line2 city state postal_code country"),
		"checkout_sessions.shipping_address":      open("phone:phone"),
		"checkout_sessions.billing_address":       open("phone:phone"),
		"checkout_sessions.shipping_options":      open("amount:amount original_amount:amount"),
		"checkout_sessions.shipping_option":       open("amount:amount original_amount:amount"),
		"invoices.shipping_address":               open("phone:phone"),
		"invoices.billing_address":                open("phone:phone"),
		"invoices.shipping_option":                open("amount:amount original_amount:amount"),
		"payment_collections.rail_state":          open("plan_id:plan checkout_url:link token_amount:amount amount_base_units:amount"),
		"merchant_config_changes.changes":         open("").with(map[string]shape{"fields": open("").with(map[string]shape{"plans": open("").with(map[string]shape{"before": plans, "after": plans})})}),
		"customers.limits":                        open("*:amount"),
		"customers.low_balance_amounts":           open("*:amount"),
		"subscriptions.tier_change_receipt":       open("amount_due_now:amount next_charge_amount:amount"),
		"products.credit_grant":                   open("amount:amount"),
		"invoice_lines.credit_grant":              open("amount:amount"),
		"checkout_session_lines.credit_grant":     open("amount:amount"),
		"prices.customer_amount":                  open("min_amount:amount max_amount:amount"),
		"prices.metered_terms":                    open("").with(map[string]shape{"pricing": rate}),
		"customer_price_overrides.pricing":        rate,
		"price_psp_bindings.configuration":        open("amount_base_units:amount"),
		"invoices.discount_snapshot":              open("amount:amount"),
		"usage_event_corrections.before_snapshot": usageSnapshot,
		"usage_event_corrections.after_snapshot":  usageSnapshot,
	}
}()

// operationShapes are what a provider operation retains, by intent type: the
// custody it froze (instrument, mandate, a HyperSwitch binding), a card's
// summary, the terms it accepted and the provider evidence it qualified. An
// unknown key there is data no writer of ours put there, so it refuses the
// export and the restore. payload and result_evidence alone are every other
// type's: instructions to a provider and what it answered, open and screened.
var operationShapes = func() map[string]shape {
	mandate := keys("id kind initial_transaction_id network_transaction_id transaction_link_id")
	instrument := keys("psp_id custodian custodian_id rail_customer_ref:vault rail_method_ref:vault network_transaction_id").with(map[string]shape{"mandate": mandate})
	hyperswitch := keys("account_id profile_id api_base_url")
	binding := keys("operation_id merchant_id psp_id kind payload_sha256:digest")
	resolution := keys("actor reason resolved_at step not_executed provider_reference")
	nmiPlan := keys("object id plan_name plan_amount plan_payments day_frequency month_frequency day_of_month")
	receipt := keys("version family").with(map[string]shape{
		"binding": binding,
		"stripe_engine": keys("one_time customer_initiated refunded_amount_minor:amount refunded disputed payment_intent_id charge_id customer_ref method_ref " +
			"amount_minor:amount currency merchant_id psp_id customer_id operation_id initial renewal_terms_sha256:digest network_transaction_id"),
		"nmi": keys("transaction_id order_reference customer_vault_id:vault vault_billing_id:vault amount:amount currency approved card_brand card_last4 network_transaction_id from_answer"),
		"stripe": keys("invoice_id status customer_id payment_method_id amount_paid:amount currency charge_id payment_intent_id collection_key " +
			"charged_amount:amount charge_currency charge_customer_id charge_paid charge_captured charge_status charge_invoice_id charge_payment_intent_id"),
	})
	nonexecution := keys("submitted_at code reason").with(map[string]shape{"binding": binding})
	rebillDecline := keys("declined_at response_code provider_reference issuer_code issuer_text card_bin response_text").with(map[string]shape{"binding": binding})
	creditGrant := keys("amount:amount currency expires_after_days starts_at expires_at")
	fencedOutcome := keys("claim_token attempt status reason")
	taxAddress := keys("country state postal_code city line1 line2")
	customerTaxID := keys("type value")
	taxValuation := keys("source_currency target_currency rate source feed_id confidence_bps published_at valued_at")
	taxLines := keys("position line_position display_name jurisdiction tax_type rate_ppm inclusive taxable_amount:amount tax_amount:amount taxability_reason provider_ref")
	renewalItem := keys("subscription_item_id position is_primary from_price_id from_product_id from_quantity price_id public_price_id product_id product_key product_name description quantity " +
		"unit_amount:amount amount:amount discount_amount:amount tax_amount:amount tax_inclusive_amount:amount access_duration_hours provider_access_default " +
		"pending_action scheduled_change_at price_migration_id tax_code").with(map[string]shape{
		"credit_grant": creditGrant,
	})
	renewal := keys("rail psp_id subscription_id customer_id from_price_id from_product_id price_id product_id product_name quantity amount:amount subtotal:amount discount_amount:amount tax_amount:amount tax_inclusive_amount:amount currency " +
		"period_start period_end access_duration_hours provider_access_default scheduled_change_at price_migration_id recurring_interval_months calendar_anchor " +
		"calendar_access_default subscription_discount_id discount_id discount_code_id tax_provider tax_provider_key tax_behavior tax_calculation_id tax_exempt removed_item_ids").with(map[string]shape{
		"credit_grant":      creditGrant,
		"discount_snapshot": keys("discount_id discount_code_id code name kind percent_bps amount:amount currency duration duration_cycles"),
		"tax_address":       taxAddress,
		"tax_valuation":     taxValuation,
		"customer_tax_id":   customerTaxID,
		"tax_lines":         taxLines,
		"items":             renewalItem,
	})
	itemChange := keys("action item_id is_primary from_price_id from_product_id from_quantity tier_group subtotal:amount tax_amount:amount tax_inclusive_amount:amount " +
		"tax_provider tax_provider_key tax_behavior tax_calculation_id tax_exempt reason").with(map[string]shape{
		"tax_address":     taxAddress,
		"tax_valuation":   taxValuation,
		"customer_tax_id": customerTaxID,
		"tax_lines":       taxLines,
	})
	refundPayload := keys("original_payment_id reservation_id amount_cents:amount currency reason refund_reason keep_access provider_target provider_transaction_id")
	refundEvidence := keys("provider_refund_id refund_status recovered_receipt verified_existing destructive_no_effect status_code response_code failure_reason").
		with(map[string]shape{"operator_resolution": resolution})
	cardSaleEvidence := keys("stripe_payment_intent_id stripe_setup_intent_id vault_id:vault authentication_required decline_code sale_submitted submitted_at submitted_db_at transaction_id payment_id " +
		"delayed_start declined not_executed not_executed_code not_dispatched reenter_card request_refused response_code response_text localization_id duplicate_refused gateway_refused failure_code resolved_absent " +
		"advice_code network_advice_code network_decline_code network_transaction_id " +
		"released_unconfirmed release_reason avs_response cvv_response decline_transaction_id card_brand card_last4 resend_armed resent_1_at resent_2_at invoice_closed answer_booked answer_checked").
		with(map[string]shape{
			"qualified_receipt": receipt.with(map[string]shape{
				"stripe_setup": keys("setup_intent_id customer_ref method_ref merchant_id psp_id customer_id operation_id proxied"),
			}),
			"operator_resolution": resolution,
		})
	initialMembershipEvidence := keys("stripe_payment_intent_id authentication_required initial_submitted submitted_at submitted_db_at not_executed request_refused " +
		"released_unconfirmed resend_armed resent_1_at resent_2_at transaction_id subscription_id subscription_item_id status message delayed_start verified_existing declined response_code " +
		"localization_id provider_subscription_id decline_code failure_code advice_code network_advice_code network_decline_code").with(map[string]shape{
		"qualified_initial_refusal": keys("kind response_code localization_id stripe_payment_intent_id stripe_failure_code stripe_decline_code advice_code " +
			"network_advice_code network_decline_code transaction_id avs cvv text").with(map[string]shape{"binding": binding}),
		"qualified_receipt": receipt, "operator_resolution": resolution,
	})
	shapes := map[string]shape{
		"payload":         open(""),
		"result_evidence": open(""),
		// A server card entry's vault and billing ids, and a card update's.
		"nmi_card_vault.result_evidence":    open("vault_id:vault billing_id:vault"),
		"nmi_payment_source_update.payload": open("new_vault_id:vault old_vault_id:vault"),
		"nmi_card_edit.payload": keys("vault:vault billing_id:vault method_ref:vault").
			with(map[string]shape{"edit": keys("exp_month exp_year reusable").with(map[string]shape{
				"billing_details": keys("name email phone").with(map[string]shape{"address": taxAddress}),
			})}),

		"method_delete.nmi.payload":         keys("billing_entry_only user_id payment_method_id rail_customer_ref:vault rail_method_ref:vault vault_environment erased_by erasure_reason"),
		"method_delete.nmi.result_evidence": keys("deleted verified_absent verified_entry_absent already_absent no_rail_customer_ref vault_id:vault billing_id:vault scoped_to_billing_entry"),
		"nmi_vault_discard.payload":         keys("vault_id:vault"),
		"nmi_vault_discard.result_evidence": keys("deleted already_absent verified_absent vault_id:vault"),
		"method_delete.token_intent.payload": keys("customer_id payment_method_id tenant_id environment erased_by erasure_reason").
			with(map[string]shape{"instrument": instrument}),
		"method_delete.token_intent.result_evidence": keys("verified_absent vendor_method_id"),
		"method_delete.session.payload": keys("customer_id payment_method_id environment detach_only erased_by erasure_reason").
			with(map[string]shape{"instrument": instrument, "binding": hyperswitch}),
		"method_delete.session.result_evidence": keys("physically_deleted detached vendor_method_id"),

		"invoice_collection.payload": keys("order_captcha_subjects initiator order_id invoice_id customer_id payment_id payment_method_id rail currency " +
			"amount:amount amount_minor:amount description provider_customer_ref").with(map[string]shape{"custodian_binding": hyperswitch, "instrument": instrument}),
		"invoice_collection.result_evidence": keys("transaction_id external_invoice_id rail declined failure_code failure_message not_executed advice_code " +
			"network_advice_code network_decline_code not_executed_code submitted_at submitted_db_at provider_contradiction verified_existing " +
			"stripe_engine stripe_payment_intent_id authentication_required decline_code invoice_closed resend_armed resent_1_at").
			with(map[string]shape{
				"stripe_recurring_decline": keys("decline_code advice_code network_advice_code network_decline_code failure_code payment_intent_id").
					with(map[string]shape{"binding": binding}),
				"qualified_receipt": receipt, "operator_resolution": resolution, "qualified_collection_nonexecution": nonexecution,
				"collection_candidate": keys("transaction_id external_invoice_id").with(map[string]shape{"binding": binding}),
			}),
		"subscription_collection.payload": keys("order_captcha_subjects initiator requested_payment_method_id previous_period_end accepted_at payment_method_id " +
			"attempt failure_count amount_minor:amount order_reference order_id").with(map[string]shape{"renewal": renewal, "instrument": instrument, "custodian_binding": hyperswitch}),
		"subscription_collection.result_evidence": keys("cancel_revoked_access_at failure_code stripe_payment_intent_id authentication_required transaction_id rail " +
			"verified_existing submitted_at submitted_db_at declined response_code not_executed not_executed_code resend_armed resent_1_at " +
			"authorization_retry_at authorization_deferred_at").with(map[string]shape{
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
			"attempt failure_count amount_minor:amount").with(map[string]shape{"renewal": renewal, "instrument": instrument}),
		"manual_rebill.result_evidence": keys("transaction_id rail verified_existing declined response_code not_executed submitted_at submitted_db_at").with(map[string]shape{
			"qualified_receipt": receipt, "operator_resolution": resolution, "rebill_decline": rebillDecline,
			"rebill_preparation": keys("subscription_id customer_vault_id:vault amount next_billing_date").with(map[string]shape{"binding": binding, "plan": nmiPlan}),
		}),
		"card_sale.payload": keys("order_captcha_subjects request_fingerprint:digest provider psp amount:amount currency description user_id e2e_run_id " +
			"payment_method_id payment_id accepted_at client_network order_id checkout_session_id recurring new_card direct_card token fingerprint reuse purchase_scoped keep_default recovery_probe").
			with(map[string]shape{
				"instrument": instrument, "custodian_binding": hyperswitch,
				"reuse_consent": mandate, "failover_routes": keys("psp_id psp rail"),
				"billing": keys("first_name last_name address1 address2 city state zip country phone:phone email"),
				"card":    keys("brand last4 exp_month exp_year"),
			}),
		"card_sale.result_evidence": cardSaleEvidence,
		"initial_membership.payload": keys("request_fingerprint:digest purchase_idempotency_key psp email e2e_run_id requested_price item_request_digest:digest").with(map[string]shape{
			"terms": keys("rail collection_policy subscription_id payment_id customer_id psp_id product_id price_id payment_method_id own_card awaiting_method product_name quantity " +
				"amount:amount recurring_amount:amount credited_amount:amount currency accepted_at period_start period_end pending cancel_after_initial access_duration_hours " +
				"provider_access_default recurring_interval_hours recurring_interval_months calendar_anchor calendar_access_default").
				with(map[string]shape{"replaces": keys("subscription_id price_id period_end credit:amount"), "adds": keys("from_quantity"), "item_change": itemChange}),
			"instrument": instrument, "custodian_binding": hyperswitch,
		}),
		"initial_membership.result_evidence": initialMembershipEvidence,
		"solana_pull.payload": keys("subscription_pda next_pull_at").with(map[string]shape{"agreement": keys("plan_fingerprint price_id product_id customer_id " +
			"description subtotal:amount amount:amount currency native_decimals token_amount:amount token_decimals period_hours access_duration_hours provider_access_default " +
			"quantity retry_attempts episode_at previous_period_end").with(map[string]shape{"row": keys("merchant_id subscription_id psp_id subscriber_wallet " +
			"authority_pda subscription_pda plan_pda merchant_address treasury mint plan_created_at_fingerprint next_pull_at")})}),
		"solana_pull.result_evidence": keys("transaction_id verified_existing reverted_transaction_id expired_transaction_id not_executed needs_qualification " +
			"decline_code").with(map[string]shape{"execution": keys("intent_id claim_attempt signature submitted_at last_valid_block_height"),
			"solana_receipt": keys("signature period_start period_end mint treasury")}),
		"tier_change.solana.payload": keys("reference last_valid_block_height old_subscription_id customer_id old_period_ends_at price_id product_id " +
			"new_subscription_pda plan_owner treasury plan_id:plan mint_symbol amount_base_units:amount period_hours plan_created_at amount:amount currency upgrade " +
			"first_charge_base_units:amount first_charge_micros:amount prepared_at"),
		"tier_change.solana.result_evidence": keys("transaction_id never_landed").with(map[string]shape{"operator_resolution": resolution}),
		"stripe_subscription_item.payload": keys("action subscription_id customer_id stripe_subscription_id item_id rail_item_id price_id product_id product_name " +
			"stripe_price_id from_price_id from_quantity quantity proration_behavior revoke_access currency amount_due_now:amount next_charge_amount:amount " +
			"period_end request_digest:digest reason").with(map[string]shape{
			"staff": keys("invoker reason"),
		}),
		"stripe_subscription_item.result_evidence": keys("action subscription_item_id rail_item_id stripe_price_id message via_verifier declined refusal refusal_code refusal_status destructive_before_effect").
			with(map[string]shape{"operator_resolution": resolution}),
		"refund.payload":         refundPayload,
		"refund.result_evidence": refundEvidence,
		"refund.ccbill.result_evidence": keys("rail_subscription_id amount results refund_refused raw_status timesRebilled refundsIssued voidsIssued " +
			"chargebacksIssued via_verifier booked refund_sent_at refund_confirmed_at provider_reference destructive_no_effect destructive_before_effect").
			with(map[string]shape{"operator_resolution": resolution}),
	}
	for name, evidence := range shapes {
		if strings.HasSuffix(name, ".result_evidence") {
			shapes[name] = evidence.with(map[string]shape{
				"fenced_outcomes": fencedOutcome.with(map[string]shape{"evidence": evidence}),
			})
		}
	}
	return shapes
}()
