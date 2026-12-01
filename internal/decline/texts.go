package decline

import (
	"strings"

	"github.com/open-rails/openrails/billing"
)

// textRule maps a response text, normalized (normalizeText), to a reason: the
// text is the pattern, or starts with it followed by a space.
type textRule struct {
	pattern string
	reason  billing.DeclineReason
}

// nmiTexts are the response texts NMI's processors send under a catch-all
// code (200, 260, 300) or none; the first match wins. A processor that files
// a text under an NMI code ("[204] Issuer Declined MCC") fixes its reason, so
// the text alone reads the same.
var nmiTexts = []textRule{
	{"issuer declined mcc", billing.DeclineTransactionNotAllowed},
	{"blocked first used", billing.DeclineTransactionNotAllowed},
	{"transaction not permitted by issuer", billing.DeclineTransactionNotAllowed},
	{"transaction not permitted by acquirer", billing.DeclineMerchantConfig},
	{"transaction not permitted by processor", billing.DeclineMerchantConfig},
	{"invalid merchant id", billing.DeclineMerchantConfig},
	{"the cc payment type", billing.DeclineBrandNotAccepted},
	{"pick up card nf", billing.DeclinePickupCard},
	{"pick up card l", billing.DeclineLostCard},
	{"pick up card s", billing.DeclineStolenCard},
	{"pick up card sf", billing.DeclineFraudulent},
	{"pick up card f", billing.DeclineFraudulent},
	{"pick up card", billing.DeclinePickupCard},
	{"customer requested stop of all recurring payments", billing.DeclineStopRecurring},
	{"insufficient funds", billing.DeclineInsufficientFunds},
	{"daily threshold exceeded", billing.DeclineOverLimit},
	{"exceeds withdrawal limit", billing.DeclineOverLimit},
	{"activity limit exceeded", billing.DeclineOverLimit},
	{"pin tries exceeded", billing.DeclineOverLimit},
	{"do not honor", billing.DeclineDoNotHonor},
	{"declined contact card issuer", billing.DeclineCallIssuer},
	{"expired card", billing.DeclineExpiredCard},
	{"invalid card number", billing.DeclineIncorrectNumber},
	{"invalid credit card number", billing.DeclineIncorrectNumber},
	{"no such issuer", billing.DeclineNoSuchIssuer},
	{"account closed", billing.DeclineInvalidAccount},
	{"no account", billing.DeclineInvalidAccount},
	{"cvv2 mismatch", billing.DeclineIncorrectCVC},
	{"security violation", billing.DeclineSecurityViolation},
	{"re enter transaction", billing.DeclineTryAgainLater},
	{"invalid transaction", billing.DeclineInvalidRequest},
	{"invalid amount", billing.DeclineInvalidRequest},
	{"duplicate transaction", billing.DeclineDuplicateTransaction},
}

// nmiGeneric are the NMI codes whose meaning is in the response text.
var nmiGeneric = map[string]bool{"200": true, "260": true, "300": true}

// normalizeText folds a response text to lowercase words: the first
// bracketed three-digit code ("[253] Pick up card - SF") is returned apart,
// and markup after <br>, REFID references and the "Non-recoverable error"
// prefix are dropped.
func normalizeText(text string) (normalized, code string) {
	text = strings.ToLower(text)
	if i := strings.Index(text, "<br"); i >= 0 {
		text = text[:i]
	}
	for i := 0; i+5 <= len(text); i++ {
		if text[i] == '[' && text[i+4] == ']' && digits(text[i+1:i+4]) {
			code, text = text[i+1:i+4], text[:i]+" "+text[i+5:]
			break
		}
	}
	words := strings.FieldsFunc(text, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
	out := words[:0]
	for i := 0; i < len(words); i++ {
		if words[i] == "refid" {
			i++
			continue
		}
		out = append(out, words[i])
	}
	normalized = strings.Join(out, " ")
	normalized = strings.TrimPrefix(normalized, "non recoverable error ")
	return normalized, code
}

func digits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// textReason is the reason a rail's response text names, if its table has one.
func textReason(rules []textRule, normalized string) (billing.DeclineReason, bool) {
	for _, rule := range rules {
		if normalized == rule.pattern || strings.HasPrefix(normalized, rule.pattern+" ") {
			return rule.reason, true
		}
	}
	return "", false
}
